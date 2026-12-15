package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rmrRepo makes a repo with publish = "manual", the given fake script and parallelism config
// lines, a bare remote, and goal g1: p, and c depending on p. g1 is run, then c is approved
// (queued: p is not published yet) and p approved (published), so c waits in the approval
// queue for p to land. It returns the repo and the bare remote.
func rmrRepo(t *testing.T, g *gates, script, parallel string) (root, bare string) {
	t.Helper()
	root = schedRepoCfg(t, script, parallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and child",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", deps: []string{"p"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare = addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g1/c"); r.code != ExitOK || !strings.Contains(r.stdout, "approved g1/c: queued") {
		t.Fatalf("approve g1/c: %+v", r)
	}
	if r := run(t, root, nil, "review", "approve", "g1/p"); r.code != ExitOK {
		t.Fatalf("approve g1/p: %+v", r)
	}
	s := openTestStore(t, root)
	if st, _ := statusOf(t, s, "g1/p"); st != store.TaskPublished {
		t.Fatalf("g1/p = %s, want published", st)
	}
	if c, err := s.GetTask(context.Background(), "g1/c"); err != nil || c.Status != store.TaskVerified || !c.Approved {
		t.Fatalf("g1/c = %+v (%v), want verified and approved (queued)", c, err)
	}
	return root, bare
}

// rmrStart starts `mill run` (every goal) with watching enabled, the given merge wait and
// millisecond keep waits. At cleanup every barrier is released, the run is cancelled and
// waited for.
func rmrStart(t *testing.T, root string, g *gates, mergeWait func(context.Context, time.Duration) bool) *asyncRun {
	t.Helper()
	return rmrStartArgs(t, root, g, mergeWait, "run")
}

// rmrStartArgs is rmrStart running `mill <args>`.
func rmrStartArgs(t *testing.T, root string, g *gates, mergeWait func(context.Context, time.Duration) bool, args ...string) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, MergeWait: mergeWait, RunWatch: true}
	go func() {
		r.done <- Run(ctx, env, args)
	}()
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

// rmrHead is task id's recorded branch head.
func rmrHead(t *testing.T, s *store.Store, id string) (head, base string) {
	t.Helper()
	b, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b.HeadSHA, b.Base
}

func TestRunMergeCheckPublishesQueuedChildOfLandedParentWhileOtherTaskRuns(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt", "g2/q": "q.txt"})
	root, bare := rmrRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	hook := ciPollConfigure(t, root, "1ms")
	hook.ciPollScript(t, "g1/p", "pending", "")
	hook.ciPollScript(t, "g1/c", "pending", "")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	// p merges on the forge before the run, so c is still queued when the run starts and the
	// first merge check lands p; q's gate holds the scheduler busy until the end of the test.
	mergeReview(t, forge(t, bare), "g1/p")
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) })

	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitStatus(t, s, r, "g1/c", store.TaskPublished)

	// The merge checks' keeper pass also queries the CI status of the c it published.
	waitSched(t, r, "the status hook to be asked about g1/c", func() bool {
		return slices.Contains(hook.ciPollCalls(t), "g1/c")
	})

	// The scheduler still runs q: c published and was queried at a merge check, not after the run.
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g2/q = %s/%s after g1/c published, want running in its gate", st, ph)
	}
	if out := r.stdout.String(); strings.Contains(out, "Done:") || strings.Contains(out, "Nothing to run") {
		t.Errorf("the run reached its summary before g1/c published:\n%s", out)
	}
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	refs := remoteRefs(t, bare)
	if got := refs["refs/heads/review/g1/c"]; got == "" || got != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %q, want the published commit %q", got, b.PublishedSHA)
	}
	// The published commit sits on the base branch that holds p's merge.
	main := gitC(t, root, "rev-parse", "origin/main")
	if parent := gitC(t, root, "rev-parse", b.PublishedSHA+"^"); parent != main {
		t.Errorf("published g1/c parent = %s, want origin/main %s", parent, main)
	}
}

func TestRunMergeCheckLeavesTaskTheSchedulerHoldsAlone(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root := schedRepoCfg(t, schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt"}),
		"max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	path := filepath.Join(root, ".mill", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `publish = "manual"`, `publish = "auto"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Held child",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", barrier: "g1-c", deps: []string{"p"}}))
	bare := addRemote(t, root)
	s := openTestStore(t, root)
	var landedChecks atomic.Int32
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		if st, _ := statusOf(t, s, "g1/p"); st == store.TaskLanded {
			landedChecks.Add(1)
		}
		return rwSleep(ctx)
	})

	// The scheduler holds c (running in its gate) on the branch of p, published.
	waitHeld(t, s, r, "g1/c")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	head, base := rmrHead(t, s, "g1/c")
	mergeReview(t, forge(t, bare), "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "merge checks after g1/p landed", func() bool { return landedChecks.Load() >= 5 })

	if st, ph := statusOf(t, s, "g1/c"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Errorf("g1/c = %s/%s, want still running in its gate", st, ph)
	}
	if h, b := rmrHead(t, s, "g1/c"); h != head || b != base {
		t.Errorf("g1/c branch = %s on %s, want unchanged %s on %s", h, b, head, base)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/c"]; ok {
		t.Error("the step published g1/c, which the scheduler holds")
	}
	// The step's keeper pass of g1 landed p and left c, which the scheduler holds, alone.
	if out := r.stdout.String(); !strings.Contains(out, "\nGoal g1:\n") || strings.Contains(out, "g1/c: restacked") {
		t.Errorf("the step did not keep g1 around the held g1/c:\n%s", out)
	}
}

// rmrShell is a fake-runner shell step that logs "s" and "e" lines to log around waiting
// for barrier name in dir ("" waits for nothing).
func rmrShell(t *testing.T, log, dir, name string) string {
	t.Helper()
	sh := "echo s >> " + testenv.Quote(log) + "; "
	if name != "" {
		sh += "{ " + testenv.WaitForFileUntilGoneScript(dir, name, "all") + "; } || exit 1; "
	}
	sh += "echo e >> " + testenv.Quote(log)
	b, err := json.Marshal(sh)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rmrMaxConcurrent replays log's "s"/"e" lines and returns the most agents running at once.
func rmrMaxConcurrent(t *testing.T, log string) (most, started int) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	n := 0
	for _, l := range strings.Fields(string(b)) {
		if l == "s" {
			n++
			started++
		} else {
			n--
		}
		most = max(most, n)
	}
	return most, started
}

func TestRunMergeCheckConflictWaitsForAFreeAgentSlot(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"shell": ` + rmrShell(t, log, "", "") + `, "output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q": {"implementer": [{"shell": ` + rmrShell(t, log, g.dir, "q-agent") + `, ` + done + `, "files": {"q.txt": "x\n"}}], ` + pass + `}
}}`
	// One agent slot; two gate slots, so q's held gate leaves one for c's gate after the move.
	root, bare := rmrRepo(t, g, script, "max_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 1\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Agent", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	// p lands on the forge together with a commit that conflicts with c's c.txt.
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	gitC(t, f, "push", "-q", "origin", "main")

	// The timer pauses in its wait when asked (paused closed, until resume closes): p merges on
	// the forge between two checks, never while a step's sync runs.
	var landedChecks atomic.Int32
	var pauseAsked atomic.Bool
	paused, resume := make(chan struct{}), make(chan struct{})
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		if st, _ := statusOf(t, s, "g1/p"); st == store.TaskLanded {
			landedChecks.Add(1)
		}
		if pauseAsked.CompareAndSwap(true, false) {
			close(paused)
			select {
			case <-resume:
			case <-ctx.Done():
				return false
			}
		}
		return rwSleep(ctx)
	})
	waitSched(t, r, "g2/q's agent to start", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})
	// Before p lands, an earlier step's drain published c onto p's review.
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	headBefore, baseBefore := rmrHead(t, s, "g1/c")
	statusBefore := store.TaskPublished
	pauseAsked.Store(true)
	waitSched(t, r, "the merge timer to pause", func() bool {
		select {
		case <-paused:
			return true
		default:
			return false
		}
	})
	mergeReview(t, f, "g1/p")
	close(resume)
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	// Several merge checks after the landing, with q's agent holding the only slot.
	waitSched(t, r, "merge checks after g1/p landed", func() bool { return landedChecks.Load() >= 5 })
	if _, started := rmrMaxConcurrent(t, log); started != 1 {
		t.Fatalf("agents started = %d while q's agent held the only slot, want 1 (no resolver)", started)
	}
	if h, _ := rmrHead(t, s, "g1/c"); h != headBefore {
		t.Errorf("g1/c head moved to %s while no agent slot was free, want %s", h, headBefore)
	}
	// The step reached the conflicting move and left c for a later check: not blocked, still
	// on p's branch at its old head (published onto p's review by an earlier step's drain).
	if out := r.stdout.String(); !strings.Contains(out, "g1/c: skipped: no agent slot is free (max_parallel)") {
		t.Errorf("the step did not report g1/c waiting for an agent slot:\n%s", out)
	}
	if c, err := s.GetTask(context.Background(), "g1/c"); err != nil || c.Status == store.TaskBlocked || c.Status != statusBefore {
		t.Fatalf("g1/c = %s (%v) while no agent slot was free, want %s (not blocked)", c.Status, err, statusBefore)
	}
	if h, b := rmrHead(t, s, "g1/c"); h != headBefore || b != baseBefore {
		t.Fatalf("g1/c branch = %s on %s while no agent slot was free, want %s on %s", h, b, headBefore, baseBefore)
	}

	// q's agent ends (its gate stays held on g2-q, which takes no agent slot): a later merge
	// check starts the resolver, and c is moved onto main and published.
	g.release(t, "q-agent")
	waitSched(t, r, "the resolver to start once the slot is free", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 2
	})
	waitSched(t, r, "g1/c to be moved onto main and published", func() bool {
		st, _ := statusOf(t, s, "g1/c")
		h, b := rmrHead(t, s, "g1/c")
		if st != store.TaskPublished || b != "main" || h == headBefore {
			return false
		}
		// Re-published: the remote review holds the forge's main (p and the conflicting c.txt),
		// and the store has recorded that push (it records after the push, so the remote moves first).
		ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]
		if ref == "" || gitC(t, bare, "merge-base", "main", ref) != gitC(t, bare, "rev-parse", "main") {
			return false
		}
		pub, err := s.GetBranch(context.Background(), "g1/c")
		return err == nil && pub.PublishedSHA == ref
	})
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/c"]; got == "" || got != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %q, want the published commit %q", got, b.PublishedSHA)
	}
	if most, _ := rmrMaxConcurrent(t, log); most > 1 {
		t.Errorf("at most %d agents ran at once across the run, want at most max_parallel = 1", most)
	}
}

func TestRunMergeCheckCIFixerWaitsForAFreeAgentSlot(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	// Each mill process plays the script from its first step: p's implementer writes p.txt, and
	// run again as the fixer it finds the file, logs itself and fixes it.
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
	// One agent slot, held by q's agent from the start of the run.
	root := schedRepoCfg(t, script, "ci_fix = true\nmax_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Published", schedTask{id: "p", file: "p.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare := addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g1/p"); r.code != ExitOK {
		t.Fatalf("approve g1/p: %+v", r)
	}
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
	r := rmrStartArgs(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, "run", "g2")
	waitSched(t, r, "g2/q's agent to start", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})

	// p's CI fails while q's agent holds the only slot: the fix is skipped with its reason.
	failure := `{"schema": "mill/status@1", "state": "failure", "url": "", "checks": [{"name": "unit", "state": "failure", "summary": "p.txt is wrong"}]}`
	if err := os.WriteFile(filepath.Join(hook.dir, "g1_p.json"), []byte(failure), 0o644); err != nil {
		t.Fatal(err)
	}
	waitSched(t, r, "the skipped CI fix of g1/p", func() bool {
		return strings.Contains(r.stdout.String(), "g1/p: skipped: no agent slot free (max_parallel); tried again at the next pass")
	})
	if _, started := rmrMaxConcurrent(t, log); started != 1 {
		t.Fatalf("agents started = %d while q's agent held the only slot, want 1 (no fixer)", started)
	}
	if h, _ := rmrHead(t, s, "g1/p"); h != headBefore {
		t.Errorf("g1/p moved to %s while no agent slot was free, want %s", h, headBefore)
	}

	// q's agent ends (its gate stays held, which takes no agent slot): a later check runs the
	// fixer and publishes the fix. The status turns pending first, so the fix is not fixed again.
	g.release(t, "q-agent")
	waitSched(t, r, "the fixer to start once the slot is free", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 2
	})
	hook.ciPollScript(t, "g1/p", "pending", "")
	g.release(t, "p-fixer")
	waitSched(t, r, "the fix of g1/p to be published", func() bool {
		ref := remoteRefs(t, bare)["refs/heads/review/g1/p"]
		return ref != "" && gitC(t, bare, "show", ref+":p.txt") == "fixed"
	})
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Errorf("g2/q = %s/%s after the fix, want running in its gate", st, ph)
	}
	if most, _ := rmrMaxConcurrent(t, log); most > 1 {
		t.Errorf("at most %d agents ran at once, want at most max_parallel = 1", most)
	}
}

func TestRunMergeCheckKeepsOtherGoalsWhileTheRunsGoalRuns(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q": ` + taskSteps(`{"q.txt": "x\n"}`) + `
}}`
	root, bare := rmrRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	// main on the forge gets a commit that conflicts with c's c.txt.
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	r := rmrStartArgs(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, "run", "g2")

	// While g2/q holds its gate, a merge check publishes goal g1's verified (queued) task c
	// onto p's review.
	waitHeld(t, s, r, "g2/q")
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	headBefore, _ := rmrHead(t, s, "g1/c")
	// p merges on the forge: a later check lands it and restacks the published c onto main
	// past the conflict (the resolver runs), and re-publishes it.
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "g1/c to be re-published, moved onto main past the conflict", func() bool {
		st, _ := statusOf(t, s, "g1/c")
		h, b := rmrHead(t, s, "g1/c")
		if st != store.TaskPublished || b != "main" || h == headBefore {
			return false
		}
		ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]
		return ref != "" && gitC(t, bare, "merge-base", "main", ref) == gitC(t, bare, "rev-parse", "main")
	})
	// The run's own goal still runs: g1 was kept by a merge check, not after the run.
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g2/q = %s/%s after g1/c published, want running in its gate", st, ph)
	}
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/c"]; got != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %q, want the published commit %q", got, b.PublishedSHA)
	}
	// Each check's work is printed as `mill keep --watch` prints it: below the goal's header,
	// also at the later check, although an earlier one printed that header too.
	const restacked = "\ng1/c: restacked onto main ("
	var blocks []string
	isRestack := func(b string) bool { return strings.Contains(b, restacked) }
	waitSched(t, r, "the output of the check that restacked g1/c", func() bool {
		out := r.stdout.String()
		blocks = rmrGoalBlocks(out, "g1")
		return strings.Contains(out, restacked)
	})
	i := slices.IndexFunc(blocks, isRestack)
	if i < 1 {
		t.Fatalf("the restack of g1/c is in block %d of goal g1, want it below the header of a later check:\n%s", i, r.stdout)
	}
	if want := "\ng1/c: republished review/g1/c at "; !strings.Contains(blocks[i], want) {
		t.Errorf("the block of the check that restacked g1/c lacks %q:\n%s", want, blocks[i])
	}
	if want := "\nPublished from queue:\n  g1/c  review/g1/c at "; !strings.Contains(strings.Join(blocks[:i], ""), want) {
		t.Errorf("the blocks of the checks before lack %q:\n%s", want, r.stdout)
	}
}

// The steps run in a fixed order: the scheduler runs whole tasks of g2 while a merge check's
// keeper pass of g1 is held in its resolver. Under -race it covers what both share.
func TestRunMergeCheckKeeperPassOverlapsRunningSchedulerTasks(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "resolver")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"shell": ` + rmrShell(t, log, g.dir, "c-resolver") + `, "output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q1": ` + taskSteps(`{"q1.txt": "x\n"}`) + `,
  "g2/q2": ` + taskSteps(`{"q2.txt": "x\n"}`) + `,
  "g2/q3": ` + taskSteps(`{"q3.txt": "x\n"}`) + `
}}`
	root, bare := rmrRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other",
		schedTask{id: "q1", file: "q1.txt", barrier: "g2-q1"},
		schedTask{id: "q2", file: "q2.txt", deps: []string{"q1"}},
		schedTask{id: "q3", file: "q3.txt", barrier: "g2-q3", deps: []string{"q2"}}))
	s := openTestStore(t, root)
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	r := rmrStartArgs(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, "run", "g2")

	waitHeld(t, s, r, "g2/q1")
	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	headBefore, _ := rmrHead(t, s, "g1/c")
	mergeReview(t, f, "g1/p")
	waitSched(t, r, "a merge check's pass to start g1/c's resolver", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})

	// The pass is held in the resolver: q1 ends, q2 runs from start to end and q3 starts.
	g.release(t, "g2-q1")
	waitStatus(t, s, r, "g2/q2", store.TaskVerified)
	waitHeld(t, s, r, "g2/q3")
	if h, _ := rmrHead(t, s, "g1/c"); h != headBefore {
		t.Fatalf("g1/c moved to %s while its resolver was held, want %s", h, headBefore)
	}

	// The pass ends while q3 still runs: g1/c is moved onto main and re-published.
	g.release(t, "c-resolver")
	waitSched(t, r, "g1/c to be re-published on main", func() bool {
		st, _ := statusOf(t, s, "g1/c")
		h, b := rmrHead(t, s, "g1/c")
		if st != store.TaskPublished || b != "main" || h == headBefore {
			return false
		}
		ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]
		return ref != "" && gitC(t, bare, "merge-base", "main", ref) == gitC(t, bare, "rev-parse", "main")
	})
	if st, ph := statusOf(t, s, "g2/q3"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Errorf("g2/q3 = %s/%s after the pass, want running in its gate", st, ph)
	}
	g.release(t, "g2-q3")
	waitStatus(t, s, r, "g2/q3", store.TaskVerified)
}

// A keeper pass routes its pipeline's progress lines to itself while it runs (Progress): the
// scheduler's tasks that start meanwhile must not write there.
//
// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestRunMergeCheckKeeperPassTakesNoProgressOfSchedulerTasks(t *testing.T) {
	g := newGates(t)
	root, _ := rmrRepo(t, g, schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt", "g2/q1": "q1.txt", "g2/q2": "q2.txt"}),
		"max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other",
		schedTask{id: "q1", file: "q1.txt", barrier: "g2-q1"},
		schedTask{id: "q2", file: "q2.txt", deps: []string{"q1"}}))
	s := openTestStore(t, root)

	// The first pass of g1 is held with its progress routed to routed.
	routed := &syncBuffer{}
	held, proceed := make(chan struct{}), make(chan struct{})
	var once atomic.Bool
	orig := keeperPassFn
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if o.Goal == "g1" && once.CompareAndSwap(false, true) {
			o.Pipeline.Progress = func(_, line string) { routed.Write([]byte(line)) }
			close(held)
			select {
			case <-proceed:
			case <-ctx.Done():
			}
			o.Pipeline.Progress = nil
		}
		return orig(ctx, o)
	}
	t.Cleanup(func() { keeperPassFn = orig })
	r := rmrStartArgs(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, "run", "g2")
	waitHeld(t, s, r, "g2/q1")
	waitSched(t, r, "a merge check's keeper pass of g1", func() bool {
		select {
		case <-held:
			return true
		default:
			return false
		}
	})

	g.release(t, "g2-q1")
	waitStatus(t, s, r, "g2/q2", store.TaskVerified)
	close(proceed)
	if got := routed.String(); got != "" {
		t.Errorf("the keeper pass received progress lines of the scheduler's tasks:\n%s", got)
	}
	if out := r.stdout.String(); !strings.Contains(out, "g2/q2 a1 implementer") {
		t.Errorf("the run did not print g2/q2's progress:\n%s", out)
	}
}

// rmrGoalBlocks returns the blocks of goal in out, in order: each from its `Goal <id>:` header
// to the next blank line.
func rmrGoalBlocks(out, goal string) []string {
	var blocks []string
	header := "Goal " + goal + ":\n"
	for _, b := range strings.Split(out, "\n\n") {
		if strings.HasPrefix(b, header) {
			blocks = append(blocks, b+"\n")
		} else if i := strings.Index(b, "\n"+header); i >= 0 {
			blocks = append(blocks, b[i+1:]+"\n")
		}
	}
	return blocks
}

func TestRunMergeCheckPrintsNewKeeperLinesUnderTheirGoalAndSection(t *testing.T) {
	t.Parallel()
	const tail = "\nCombined check: not run (fewer than two branches are ready).\n"
	// Each pass is what keepPass printed at one merge check; want is what the run shows of it.
	var last map[string]bool
	for _, tc := range []struct{ name, pass, want string }{
		{"first check shows everything",
			"\nGoal g1:\nRebased:\n  g1/a  onto main (1)\n\nGoal g2:\nNothing to do.\n" + tail,
			"\nGoal g1:\nRebased:\n  g1/a  onto main (1)\n\nGoal g2:\nNothing to do.\n" + tail},
		{"nothing new shows nothing",
			"\nGoal g1:\nRebased:\n  g1/a  onto main (1)\n\nGoal g2:\nNothing to do.\n" + tail, ""},
		{"a section another goal had too keeps its header and title",
			"\nGoal g1:\nRebased:\n  g1/a  onto main (1)\n\nGoal g2:\nRebased:\n  g2/x  onto main (1)\n" + tail,
			"\nGoal g2:\nRebased:\n  g2/x  onto main (1)\n"},
		{"a new entry of a repeated section keeps its header and title",
			"\nGoal g1:\nRebased:\n  g1/a  onto main (1)\n  g1/b  onto main (1)\n\nGoal g2:\nNothing to do.\n" + tail,
			"\nGoal g1:\nRebased:\n  g1/b  onto main (1)\n\nGoal g2:\nNothing to do.\n"},
		{"a changed reason is shown with its task, and the next step with its blank line",
			"\nGoal g1:\nBlocked:\n  g1/a  gate failed\n    see log\n\nNext: inspect blocked tasks with `mill task show <id>`.\n" + tail,
			"\nGoal g1:\nBlocked:\n  g1/a  gate failed\n    see log\n\nNext: inspect blocked tasks with `mill task show <id>`.\n"},
		{"only the combined check changed",
			"\nGoal g1:\nBlocked:\n  g1/a  gate failed\n    see log\n\nNext: inspect blocked tasks with `mill task show <id>`.\n\nCombined check: failed.\n  culprit: g1/b\n",
			"\nCombined check: failed.\n  culprit: g1/b\n"},
		{"a goal whose pass failed shows its header",
			"\nGoal g3:\n\nCombined check: failed.\n  culprit: g1/b\n", "\nGoal g3:\n"},
	} {
		// The cases run in order: each check is compared with the one before it.
		var got string
		got, last = newKeepLines(tc.pass, last)
		if got != tc.want {
			t.Errorf("%s: shown:\n%q\nwant:\n%q", tc.name, got, tc.want)
		}
	}
}
