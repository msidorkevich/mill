package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// blockedUpBuffer is an output buffer the test reads while the run writes it.
type blockedUpBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *blockedUpBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *blockedUpBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// blockedUpWaitLine is the line a run prints while goal g2 waits for the operator.
const blockedUpWaitLine = "Goal g2 is blocked; waiting for the operator: run mill run g2 --retry-blocked to retry."

// blockedUpRepo makes a repo with publish = "auto", a bare remote and a one-task goal g2 whose
// check passes only once the file gate exists: without it the task blocks after its one attempt.
// The implementer and verifier have a step for each of two attempts.
func blockedUpRepo(t *testing.T, extraCfg string) (root, bare, gate string) {
	t.Helper()
	gate = filepath.Join(t.TempDir(), "go")
	steps := `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}},
	                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w2\n"}}],
	           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
	                        {"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	root = goalRepo(t, `{"tasks": {"g2/a": `+steps+`}}`, "publish = \"auto\"\n"+extraCfg)
	plan := strings.Replace(rwPlan, `"test -f w.txt"`, `"test -f `+gate+`"`, 1)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	return root, addRemote(t, root), gate
}

// blockedUpStart starts `mill run g2` with watching after the run enabled, millisecond
// scheduler polls and keep waits, and returns its output and a channel with its result.
func blockedUpStart(t *testing.T, ctx context.Context, root string, watch bool) (*blockedUpBuffer, <-chan result, testenv.End) {
	t.Helper()
	out, errb := &blockedUpBuffer{}, &blockedUpBuffer{}
	env := Env{Stdout: out, Stderr: errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: watch}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out.String(), errb.String())
		}
	})
	done, end := swuGo("mill run returned", func() result {
		code := Run(ctx, env, []string{"run", "g2"})
		return result{code: code, stdout: out.String(), stderr: errb.String()}
	})
	return out, done, end
}

// blockedUpTask reads the status of task id.
func blockedUpTask(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

func TestBlockedUpRunWaitsForOperatorThenRunsTheRetryAndEndsWhenLanded(t *testing.T) {
	t.Parallel()
	root, bare, gate := blockedUpRepo(t, "")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockedUpStart(t, ctx, root, true)

	testenv.EventuallyUntil(t, "the run says it waits for the operator", func() bool {
		return strings.Contains(out.String(), blockedUpWaitLine)
	}, end)
	select {
	case r := <-done:
		t.Fatalf("the run ended while its goal waits for the operator: %+v", r)
	default:
	}
	if !rwLockHeld(t, root) {
		t.Error("the run lock is free while the run waits for the operator")
	}
	if strings.Contains(out.String(), "Nothing left to watch") {
		t.Errorf("the run says nothing is left to watch while its goal is blocked:\n%s", out.String())
	}
	s := openTestStore(t, root)
	if st := blockedUpTask(t, s, "g2/a"); st != store.TaskBlocked {
		t.Fatalf("g2/a = %s, want blocked", st)
	}

	// The operator fixes the cause and asks for a retry while the run waits.
	if err := os.WriteFile(gate, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestRetry(context.Background(), "g2"); err != nil {
		t.Fatal(err)
	}
	testenv.EventuallyUntil(t, "the run publishes the retried task", func() bool {
		st := blockedUpTask(t, s, "g2/a")
		return st == store.TaskPublished || st == store.TaskCIGreen || st == store.TaskMergeable
	}, end)
	mergeReview(t, forge(t, bare), "g2/a")
	r := testenv.Receive(t, "the run's end after its goal landed", done)
	if r.code == ExitError {
		t.Fatalf("run: %+v", r)
	}
	for _, want := range []string{blockedUpWaitLine, "Retry requested for goal g2", "Landed: g2"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if n := strings.Count(r.stdout, blockedUpWaitLine); n != 1 {
		t.Errorf("the waiting line is printed %d times, want once:\n%s", n, r.stdout)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the run ended")
	}
}

func TestBlockedUpRunEndsWhenCancelledWhileWaiting(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockedUpStart(t, ctx, root, true)
	testenv.EventuallyUntil(t, "the run says it waits for the operator", func() bool {
		return strings.Contains(out.String(), blockedUpWaitLine)
	}, end)
	cancel()
	r := testenv.Receive(t, "the run's end after the cancel", done)
	if r.code != ExitNotVerified {
		t.Fatalf("run = %d, want %d (the goal is blocked): %+v", r.code, ExitNotVerified, r)
	}
	if !strings.Contains(r.stdout, "Blocked: g2/a blocked") {
		t.Errorf("output lacks the blocked summary:\n%s", r.stdout)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the run was cancelled")
	}
}

func TestBlockedUpRunWithoutWatchingExitsAsBefore(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, cfg string
		watch     bool
	}{
		{"config", "watch_after_run = false\n", true},
		{"env", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, _, _ := blockedUpRepo(t, c.cfg)
			_, done, _ := blockedUpStart(t, testenv.HangContext(t), root, c.watch)
			r := testenv.Receive(t, "the run's end", done)
			if r.code != ExitNotVerified {
				t.Fatalf("run = %d, want %d: %+v", r.code, ExitNotVerified, r)
			}
			if !strings.Contains(r.stdout, "mill run g2 --retry-blocked") {
				t.Errorf("output lacks the retry command:\n%s", r.stdout)
			}
			if strings.Contains(r.stdout, "waiting for the operator") {
				t.Errorf("a run without watching waits for the operator:\n%s", r.stdout)
			}
		})
	}
}

// needsClearBlock blocks task g2/a of root, recording c as what clears it unless c is nil.
func needsClearBlock(t *testing.T, root string, c *store.BlockClear) *store.Store {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	for _, st := range []string{store.TaskRunning, store.TaskBlocked} {
		if err := s.SetTaskStatus(ctx, "g2/a", st, store.PhaseGate, "check failed"); err != nil {
			t.Fatal(err)
		}
	}
	if c != nil {
		if err := s.SetBlockClear(ctx, "g2/a", *c); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestRunBlockedLinesWaitForTheOperatorOnlyForOperatorBlocks(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	s := needsClearBlock(t, root, nil)
	ctx := context.Background()
	lines, err := blockedGoalLines(ctx, s, []string{"g2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{blockedUpWaitLine}; !slices.Equal(lines, want) {
		t.Errorf("operator block: lines = %q, want %q", lines, want)
	}
	if err := s.SetBlockClear(ctx, "g2/a", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a"}); err != nil {
		t.Fatal(err)
	}
	lines, err = blockedGoalLines(ctx, s, []string{"g2"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"Goal g2 is blocked; g2/a clears when g1/a lands."}; !slices.Equal(lines, want) {
		t.Errorf("self-clearing block: lines = %q, want %q", lines, want)
	}
}

func TestRunBlockedSelfClearingGoalKeepsTheRunUpWithoutWaitingForTheOperator(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	// The goal itself cannot land while its only task is blocked: the condition never holds here.
	needsClearBlock(t, root, &store.BlockClear{Kind: store.ClearGoalLands, Ref: "g2"})
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockedUpStart(t, ctx, root, true)
	const want = "Goal g2 is blocked; g2/a clears when g2 lands."
	testenv.EventuallyUntil(t, "the run says what clears the block", func() bool {
		return strings.Contains(out.String(), want)
	}, end)
	select {
	case r := <-done:
		t.Fatalf("the run ended while its goal waits for its block to clear: %+v", r)
	default:
	}
	if !rwLockHeld(t, root) {
		t.Error("the run lock is free while the run waits for the block to clear")
	}
	cancel()
	r := testenv.Receive(t, "the run's end after the cancel", done)
	if strings.Contains(r.stdout, "waiting for the operator") {
		t.Errorf("a goal whose block clears itself waits for the operator:\n%s", r.stdout)
	}
}
