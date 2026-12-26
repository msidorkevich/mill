package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// A merge check does not wait for the keeper pass a check before it started: while that pass is
// held in g1/c's resolver, g2/q merges on the forge and the next check lands it.
func TestMergeCheckLandsWhileKeeperPassIsBusy(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "resolver")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"shell": ` + rmrShell(t, log, g.dir, "c-resolver") + `, "output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q": ` + taskSteps(`{"q.txt": "x\n"}`) + `
}}`
	root, bare := rmrRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\npublish_stacked = true\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt"}))
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run g2: %+v", r)
	}
	if r := run(t, root, nil, "review", "approve", "g2/q"); r.code != ExitOK {
		t.Fatalf("approve g2/q: %+v", r)
	}
	s := openTestStore(t, root)
	if st, _ := statusOf(t, s, "g2/q"); st != store.TaskPublished {
		t.Fatalf("g2/q = %s, want published", st)
	}
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	gitC(t, f, "push", "-q", "origin", "main")

	// The merge checks run back to back, each after an injected wait that counts them.
	var checks atomic.Int64
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		checks.Add(1)
		return rwSleep(ctx)
	})

	waitStatus(t, s, r, "g1/c", store.TaskPublished)
	mergeReview(t, f, "g1/p")
	waitSched(t, r, "a merge check's pass to start g1/c's resolver", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})

	// The pass is held in the resolver: g2/q merges and a later merge check lands it.
	mergeReview(t, f, "g2/q")
	waitStatus(t, s, r, "g2/q", store.TaskLanded)
	waitSched(t, r, "the merge check to report g2/q landed", func() bool {
		return strings.Contains(r.stdout.String(), "g2/q: merged on the forge; landed")
	})
	// The landing check's wait comes after it: the timer goes on with the pass still held.
	after := checks.Load()
	waitSched(t, r, "one more merge check", func() bool { return checks.Load() > after })
	if b, err := os.ReadFile(log); err != nil || strings.Join(strings.Fields(string(b)), " ") != "s" {
		t.Fatalf("resolver log = %q (%v) after g2/q landed, want the held resolver started and still running", b, err)
	}

	// The pass goes on once released: g1/c is resolved and re-published.
	headBefore, _ := rmrHead(t, s, "g1/c")
	g.release(t, "c-resolver")
	waitSched(t, r, "g1/c to be re-published on main", func() bool {
		st, _ := statusOf(t, s, "g1/c")
		h, b := rmrHead(t, s, "g1/c")
		return st == store.TaskPublished && b == "main" && h != headBefore
	})
}

// Kicks that come while a pass runs start one more pass after it, however many they are, and
// wait returns only once the loop's passes ended.
func TestPassLoopCoalescesKicksWhileAPassRunsAndWaitsForIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var l passLoop
	var runs, ended atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	pass := func(context.Context) {
		if runs.Add(1) == 1 {
			close(started)
			<-release
		}
		ended.Add(1)
	}
	l.kick(ctx, pass)
	testenv.Receive(t, "the first pass to start", started)
	for range 3 {
		l.kick(ctx, pass) // the first pass is held: these return at once
	}
	close(release)
	l.wait()
	if n, e := runs.Load(), ended.Load(); n != 2 || e != 2 {
		t.Errorf("passes run = %d, ended = %d when wait returned, want 2 and 2", n, e)
	}

	// A kick after the loop went idle starts a pass of its own.
	l.kick(ctx, pass)
	l.wait()
	if n := runs.Load(); n != 3 {
		t.Errorf("passes run = %d after one more kick, want 3", n)
	}
}

// A kick whose context ended while a pass ran starts no more passes.
func TestPassLoopStartsNoPassAfterItsContextEnded(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	var l passLoop
	var runs atomic.Int64
	started, release := make(chan struct{}), make(chan struct{})
	l.kick(ctx, func(context.Context) {
		runs.Add(1)
		close(started)
		<-release
	})
	testenv.Receive(t, "the pass to start", started)
	l.kick(ctx, func(context.Context) { runs.Add(1) })
	cancel()
	close(release)
	l.wait()
	if n := runs.Load(); n != 1 {
		t.Errorf("passes run = %d, want 1: the loop's context ended before the second", n)
	}
}
