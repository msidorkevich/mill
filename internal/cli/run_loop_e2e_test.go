package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests drive one `mill run` (every goal, watching enabled) and check that its loop keeps
// the goals that are not running: the merge timer lands, restacks and re-publishes them, and a
// goal approved late is started, all in the one process. Every interval is a millisecond and
// the clock is fixed; the tests poll with a deadline and never sleep to wait for state.

const loopE2EParallel = "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n"

// loopE2EConfigure sets watch_after_run in root's config when watchAfterRun is not empty
// ("true" or "false"). The merge check and watch intervals are no config keys: the tests inject
// millisecond waits through Env.MergeWait and Env.KeepWait.
func loopE2EConfigure(t *testing.T, root, watchAfterRun string) {
	t.Helper()
	if watchAfterRun == "" {
		return
	}
	path := project.PathsAt(root).Config
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	top := "watch_after_run = " + watchAfterRun + "\n"
	if err := os.WriteFile(path, append([]byte(top), raw...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// loopE2EWaits counts the waits of the run's merge timer.
type loopE2EWaits struct{ merge atomic.Int32 }

// loopE2EStart starts `mill <args>` with watching enabled, an injected clock and millisecond
// merge and keep waits. At cleanup every barrier is released, the run is cancelled and waited for.
func loopE2EStart(t *testing.T, root string, g *gates, w *loopE2EWaits, args ...string) *asyncRun {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now:       func() time.Time { return now },
		KeepWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		MergeWait: func(ctx context.Context, _ time.Duration) bool { w.merge.Add(1); return rwSleep(ctx) },
		RunWatch:  true}
	go func() { r.done <- Run(ctx, env, args) }()
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

// loopE2ERepo is rmrRepo with the millisecond config: goal g1 with p published and c queued
// behind it.
func loopE2ERepo(t *testing.T, g *gates, watchAfterRun string) (root, bare string) {
	t.Helper()
	root, bare = rmrRepo(t, g, loopE2EScript(), loopE2EParallel)
	loopE2EConfigure(t, root, watchAfterRun)
	return root, bare
}

// loopE2EScript is the fake script of g1/p, g1/c (its resolver merges c.txt) and g2/q.
func loopE2EScript() string {
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	return `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q": ` + taskSteps(`{"q.txt": "x\n"}`) + `
}}`
}

// loopE2EConflictOnMain makes the forge's main hold a commit that conflicts with c's c.txt and
// returns the forge's clone.
func loopE2EConflictOnMain(t *testing.T, bare string) string {
	t.Helper()
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	return f
}

// loopE2ERepublishedOnMain reports whether task id is published on main with a head other
// than before, and its remote review branch holds main and the recorded published commit.
func loopE2ERepublishedOnMain(t *testing.T, s *store.Store, bare, id, before string) bool {
	t.Helper()
	st, _ := statusOf(t, s, id)
	h, b := rmrHead(t, s, id)
	if st != store.TaskPublished || b != "main" || h == before {
		return false
	}
	ref := remoteRefs(t, bare)["refs/heads/review/"+id]
	if ref == "" || gitC(t, bare, "merge-base", "main", ref) != gitC(t, bare, "rev-parse", "main") {
		return false
	}
	br, err := s.GetBranch(context.Background(), id)
	return err == nil && br.PublishedSHA == ref
}

// loopE2ENotExited fails if the run already returned.
func loopE2ENotExited(t *testing.T, r *asyncRun, why string) {
	t.Helper()
	select {
	case code := <-r.done:
		r.done <- code
		t.Fatalf("the run exited (code %d) %s:\n%s", code, why, r.stdout)
	default:
	}
}

func TestRunLoopRestacksPublishedConflictWhileAnotherGoalsTaskRuns(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare := loopE2ERepo(t, g, "")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	f := loopE2EConflictOnMain(t, bare)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// g2/q is held in its gate; the merge timer publishes g1's queued c onto p's review.
	waitHeld(t, s, r, "g2/q")
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	before, _ := rmrHead(t, s, "g1/c")
	// p merges on the forge: the timer lands it, and the resolver restacks c onto main past the
	// conflict and re-publishes it, while g2/q is still running.
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "g1/c to be restacked by the resolver and re-published on main", func() bool {
		return loopE2ERepublishedOnMain(t, s, bare, "g1/c", before)
	})
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g2/q = %s/%s after g1/c was re-published, want still running in its gate", st, ph)
	}
	if n := joinE2EAttempts(t, s, "g1/c", "resolver"); n != 1 {
		t.Errorf("g1/c resolver attempts = %d, want 1", n)
	}
	if got := gitC(t, bare, "show", remoteRefs(t, bare)["refs/heads/review/g1/c"]+":c.txt"); got != "resolved" {
		t.Errorf("published c.txt = %q, want the resolver's %q", got, "resolved")
	}
	if out := r.stdout.String(); strings.Contains(out, "Done:") {
		t.Errorf("the run reached its summary while g2/q held its gate:\n%s", out)
	}
}

func TestRunLoopStartsCIFixerAlongsideRunningTaskWithinMaxParallel(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	// The fake-runner steps of the two agents append "s" to log when they start and "e" when
	// they end: rmrMaxConcurrent replays that counter. Each mill process plays the script from
	// its first step: p's implementer writes p.txt, and run again as the fixer it finds the
	// file, logs itself and fixes it.
	var fixer string
	if err := json.Unmarshal([]byte(rmrShell(t, log, g.dir, "p-fixer")), &fixer); err != nil {
		t.Fatal(err)
	}
	pShell, err := json.Marshal("if [ -f p.txt ]; then " + fixer + "; echo fixed > p.txt; else echo x > p.txt; fi")
	if err != nil {
		t.Fatal(err)
	}
	script := `{"tasks": {
  "g1/p": {"implementer": [{"shell": ` + string(pShell) + `, ` + done + `}], "verifier": [` + verdict + `]},
  "g2/q": {"implementer": [{"shell": ` + rmrShell(t, log, g.dir, "q-agent") + `, ` + done + `, "files": {"q.txt": "x\n"}}], "verifier": [` + verdict + `]}
}}`
	const maxParallel = 2
	root := schedRepoCfg(t, script, "ci_fix = true\nmax_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Published", schedTask{id: "p", file: "p.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare := addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g1/p"); r.code != ExitOK {
		t.Fatalf("approve g1/p: %+v", r)
	}
	loopE2EConfigure(t, root, "")
	hook := ciPollConfigure(t, root, "1ms")
	// The hook answers only CI status queries: it exits 64 (unsupported) for every other one.
	testenv.WriteExecutable(t, filepath.Join(hook.dir, "status.sh"), []byte(`id=$(sed -n 's/.*"task_id":"\([^"]*\)".*/\1/p')
f='`+hook.dir+`'/$(echo "$id" | tr / _).json
[ -n "$id" ] || exit 64
cat "$f"
`))
	hook.ciPollScript(t, "g1/p", "pending", "")
	approvePlan(t, root, "g2", schedPlan(t, g, "Agent", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	headBefore, _ := rmrHead(t, s, "g1/p")
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// q's agent runs (held in its fake-runner step); p's CI fails, so a fixer starts beside it.
	waitSched(t, r, "g2/q's agent to start", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})
	failure := `{"schema": "mill/status@1", "state": "failure", "url": "", "checks": [{"name": "unit", "state": "failure", "summary": "p.txt is wrong"}]}`
	if err := os.WriteFile(filepath.Join(hook.dir, "g1_p.json"), []byte(failure), 0o644); err != nil {
		t.Fatal(err)
	}
	waitSched(t, r, "the fixer to start while q's agent still runs", func() bool {
		most, started := rmrMaxConcurrent(t, log)
		return started == 2 && most == 2
	})
	if st, _ := statusOf(t, s, "g2/q"); st != store.TaskRunning {
		t.Errorf("g2/q = %s while the fixer runs, want running", st)
	}
	// The status turns pending first, so the fix is not fixed again; then both agents end.
	hook.ciPollScript(t, "g1/p", "pending", "")
	g.release(t, "p-fixer", "q-agent")
	waitSched(t, r, "the fix of g1/p to be published", func() bool {
		ref := remoteRefs(t, bare)["refs/heads/review/g1/p"]
		return ref != "" && gitC(t, bare, "show", ref+":p.txt") == "fixed"
	})
	if h, _ := rmrHead(t, s, "g1/p"); h == headBefore {
		t.Errorf("g1/p head is still %s after its fix", h)
	}
	if most, started := rmrMaxConcurrent(t, log); most > maxParallel || started != 2 {
		t.Errorf("most agents at once = %d (started %d), want at most max_parallel = %d and 2 started", most, started, maxParallel)
	}
}

// loopE2EWorkRun starts a run of g1 (p published, c queued) and g2/q, which ends at once, and
// waits until g2's summary is printed: the work has ended and the loop keeps g1.
func loopE2EWorkRun(t *testing.T, watchAfterRun string) (bare string, s *store.Store, r *asyncRun, w *loopE2EWaits) {
	t.Helper()
	g := newGates(t)
	root, bare := loopE2ERepo(t, g, watchAfterRun)
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt"}))
	s = openTestStore(t, root)
	w = &loopE2EWaits{}
	r = loopE2EStart(t, root, g, w, "run")
	waitSched(t, r, "the work of the run to end", func() bool {
		return strings.Contains(r.stdout.String(), "Done: all tasks are verified, on branches mill/g2/*.")
	})
	return bare, s, r, w
}

func TestRunLoopKeepsLandingAndRestackingAfterWorkAndExitsWhenGoalLands(t *testing.T) {
	t.Parallel()
	bare, s, r, _ := loopE2EWorkRun(t, "true")
	f := loopE2EConflictOnMain(t, bare)
	// The work ended; the same loop publishes c, lands p and restacks c.
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	before, _ := rmrHead(t, s, "g1/c")
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "g1/c to be restacked and re-published after the work ended", func() bool {
		return loopE2ERepublishedOnMain(t, s, bare, "g1/c", before)
	})
	loopE2ENotExited(t, r, "before g1 landed")
	mergeReview(t, f, "g1/c")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("run: exit %d\nstdout:\n%s\nstderr:\n%s", code, r.stdout, r.stderr)
	}
	out := r.stdout.String()
	if !strings.Contains(out, "Landed: g1") {
		t.Errorf("output lacks %q:\n%s", "Landed: g1", out)
	}
	// The goal was kept from its publish on: the end of the work announces no new phase.
	if w, d := strings.LastIndex(out, "Watching g1"), strings.Index(out, "Done: all tasks"); w > d {
		t.Errorf("the run announces a watch after its work:\n%s", out)
	}
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskLanded {
		t.Errorf("g1/c = %s, want landed", st)
	}
	if g, err := s.GetGoal(context.Background(), "g1"); err != nil || g.Status != store.GoalLanded {
		t.Errorf("goal g1 = %+v (%v), want landed", g, err)
	}
}

func TestRunLoopExitsWithItsWorkWhenWatchAfterRunIsFalse(t *testing.T) {
	t.Parallel()
	_, s, r, w := loopE2EWorkRun(t, "false")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("run: exit %d\nstdout:\n%s\nstderr:\n%s", code, r.stdout, r.stderr)
	}
	out := r.stdout.String()
	for _, bad := range []string{"Watching", "Landed:"} {
		if strings.Contains(out, bad) {
			t.Errorf("the run watched after its work (%q):\n%s", bad, out)
		}
	}
	if n := w.merge.Load(); n != 0 {
		t.Errorf("the merge timer waited %d times, want 0: nothing is kept", n)
	}
	// g1 is left as it was: p published, c still queued.
	for id, want := range map[string]string{"g1/p": store.TaskPublished, "g1/c": store.TaskVerified, "g2/q": store.TaskVerified} {
		if st, _ := statusOf(t, s, id); st != want {
			t.Errorf("%s = %s, want %s", id, st, want)
		}
	}
}

func TestRunLoopForGoalBRepublishesGoalAsVerifiedTask(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare := loopE2ERepo(t, g, "")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt"}))
	s := openTestStore(t, root)
	// p merged on the forge before the run: c, verified and approved, is only queued.
	f := forge(t, bare)
	mergeReview(t, f, "g1/p")
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskVerified {
		t.Fatalf("g1/c = %s before the run, want verified (queued)", st)
	}
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run", "g2")

	// The run of g2 lands p and publishes g1's c onto main, whatever its own goal.
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	waitStatus(t, s, r, "g2/q", store.TaskVerified)
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]
	if ref == "" || ref != b.PublishedSHA {
		t.Fatalf("remote review/g1/c = %q, want the published commit %q", ref, b.PublishedSHA)
	}
	if parent, main := gitC(t, bare, "rev-parse", ref+"^"), gitC(t, bare, "rev-parse", "main"); parent != main {
		t.Errorf("published g1/c parent = %s, want the forge's main %s", parent, main)
	}
	if n := joinE2EAttempts(t, s, "g1/c", "implementer"); n != 1 {
		t.Errorf("g1/c implementer attempts = %d, want 1: publishing runs no agent again", n)
	}
	// The run keeps g1 until it lands, then ends.
	mergeReview(t, f, "g1/c")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("run g2: exit %d\nstdout:\n%s\nstderr:\n%s", code, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout.String(), "Landed: g1") {
		t.Errorf("output lacks %q:\n%s", "Landed: g1", r.stdout)
	}
}

func TestRunLoopStartsGoalApprovedAfterAllTasksEnded(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, _ := loopE2ERepo(t, g, "")
	s := openTestStore(t, root)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// Every task has ended (g1/p is published, g1/c queued): the run only keeps g1.
	waitSched(t, r, "the run to have nothing left to run", func() bool {
		out := r.stdout.String()
		return strings.Contains(out, "Nothing to run") && strings.Contains(out, "Watching g1")
	})
	if _, _, held, err := runlock.Holder(project.PathsAt(root).RunLock); err != nil || !held {
		t.Fatalf("the run lock is not held while the run keeps g1: held %v, err %v", held, err)
	}
	approvePlan(t, root, "g2", schedPlan(t, g, "Late", schedTask{id: "q", file: "q.txt"}))

	// The same process starts it and runs it to its end.
	waitStatus(t, s, r, "g2/q", store.TaskVerified)
	waitSched(t, r, "goal g2 to be reported done", func() bool {
		return strings.Contains(r.stdout.String(), "goal g2: done")
	})
	loopE2ENotExited(t, r, "while g1 was unlanded")
	out := r.stdout.String()
	for _, want := range []string{"g2/q: started", "g2/q: verified", "goal g2: done"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if n := joinE2EAttempts(t, s, "g2/q", "implementer"); n != 1 {
		t.Errorf("g2/q implementer attempts = %d, want 1", n)
	}
}
