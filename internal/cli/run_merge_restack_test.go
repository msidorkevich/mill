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
	ctx, cancel := context.WithCancel(context.Background())
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, MergeWait: mergeWait, RunWatch: true}
	go func() {
		r.done <- Run(ctx, env, []string{"run"})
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
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	// p merges on the forge before the run, so c is still queued when the run starts and the
	// first merge check lands p; q's gate holds the scheduler busy until the end of the test.
	mergeReview(t, forge(t, bare), "g1/p")
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) })

	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitStatus(t, s, r, "g1/c", store.TaskPublished)

	// The scheduler still runs q: c published at a merge check, not after the run.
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
	// The step ran no CI status query: the status hook was asked about no task.
	if calls := hook.ciPollCalls(t); len(calls) != 0 {
		t.Errorf("the status hook ran for %v while the scheduler worked, want none", calls)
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
	// The step saw c and left it alone because the scheduler's claim made it busy.
	if out := r.stdout.String(); !strings.Contains(out, "g1/c: busy (") || !strings.Contains(out, "restacked at a later merge check") {
		t.Errorf("the step did not list g1/c busy:\n%s", out)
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
