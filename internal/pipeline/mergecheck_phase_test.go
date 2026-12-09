package pipeline_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// mcpEnv is a goal with verified task a and task b sharing a directory with it, whose merge
// check command creates mark and then blocks reading the fifo hold until the test writes to it.
type mcpEnv struct {
	*mergeCheckEnv
	mark, hold string
}

// mcpSetup sets up mcpEnv with an injected clock and runs a to verified.
func mcpSetup(t *testing.T) *mcpEnv {
	t.Helper()
	dir := t.TempDir()
	mark, hold := filepath.Join(dir, "started"), filepath.Join(dir, "hold")
	if err := syscall.Mkfifo(hold, 0o600); err != nil {
		t.Skipf("cannot create a fifo: %v", err)
	}
	e := mergeCheckSetup(t, "touch '"+mark+"' && cat '"+hold+"' >/dev/null", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/a.go": "package pkg\n"}),
		"b": mcTask(map[string]string{"pkg/b.go": "package pkg\n"}),
	}})
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	e.p.Now = func() time.Time { return clock }
	// a has no verified sibling yet, so its merge check does not run.
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}
	return &mcpEnv{mergeCheckEnv: e, mark: mark, hold: hold}
}

// mcpStart runs b in the background and returns its result channel once the merge check
// command has started.
func (e *mcpEnv) mcpStart(t *testing.T, ctx context.Context) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := e.p.Run(ctx, e.id("b"))
		done <- err
	}()
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(e.mark); err == nil {
			return done
		}
		if time.Now().After(deadline) {
			t.Fatalf("the merge check command did not start\n%s", e.out)
		}
		select {
		case err := <-done:
			t.Fatalf("Run of b returned before the merge check command started: %v\n%s", err, e.out)
		case <-time.After(mergeCheckPoll):
		}
	}
}

// mcpWait waits for b's run to return and fails on an error.
func (e *mcpEnv) mcpWait(t *testing.T, done <-chan error) {
	t.Helper()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run of b: %v\n%s", err, e.out)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Run of b did not return\n%s", e.out)
	}
}

// mcpRelease lets the blocked merge check command finish successfully.
func (e *mcpEnv) mcpRelease(t *testing.T) {
	t.Helper()
	f, err := os.OpenFile(e.hold, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// mcpStatuses returns the status/phase pairs of b's task-status events, in order.
func (e *mcpEnv) mcpStatuses(t *testing.T) [][2]string {
	t.Helper()
	var out [][2]string
	for _, raw := range e.events(t, "b", "task-status") {
		var d struct{ Status, Phase string }
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, [2]string{d.Status, d.Phase})
	}
	return out
}

// mcpWork counts b's attempt rows and its gate and verdict events.
func (e *mcpEnv) mcpWork(t *testing.T) (attempts, gates, verdicts int) {
	t.Helper()
	as, err := e.s.Attempts(context.Background(), e.id("b"))
	if err != nil {
		t.Fatal(err)
	}
	return len(as), len(e.events(t, "b", "task-gate")), len(e.events(t, "b", "task-verdict"))
}

func TestMergeCheckInterruptBlocksAndResumesAtMergeCheck(t *testing.T) {
	t.Parallel()
	e := mcpSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := e.mcpStart(t, ctx)
	cancel()
	e.mcpWait(t, done)
	b := e.status(t, "b")
	if b.Status != store.TaskBlocked || b.Reason != "interrupted" || b.Phase != store.PhaseMergeCheck {
		t.Fatalf("b after the interrupt = %s/%q/%q, want blocked/interrupted/%s\n%s", b.Status, b.Reason, b.Phase, store.PhaseMergeCheck, e.out)
	}
	for _, s := range e.mcpStatuses(t) {
		if s[0] == store.TaskVerified || s[0] == store.TaskFailed {
			t.Fatalf("b status events %v include %s before the merge check passed", e.mcpStatuses(t), s[0])
		}
	}
	attempts, gates, verdicts := e.mcpWork(t)

	e.p.Cfg.MergeCheckCmd = "true"
	out := e.run(t, "b")
	if out.Status != store.TaskVerified {
		t.Fatalf("b resumed = %+v, want verified\n%s", out, e.out)
	}
	if got := e.status(t, "b").Status; got != store.TaskVerified {
		t.Fatalf("b = %s, want verified", got)
	}
	a2, g2, v2 := e.mcpWork(t)
	if a2 != attempts || g2 != gates || v2 != verdicts {
		t.Errorf("resumed run recorded attempts/gates/verdicts %d/%d/%d, want %d/%d/%d (no implementer, gate or verifier)\n%s",
			a2, g2, v2, attempts, gates, verdicts, e.out)
	}
	e.assertNoMergeCheckWorktree(t)
}

func TestTaskIsRunningInMergeCheckPhaseWhileCheckRuns(t *testing.T) {
	t.Parallel()
	e := mcpSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := e.mcpStart(t, ctx)
	b := e.status(t, "b")
	if b.Status != store.TaskRunning || b.Phase != store.PhaseMergeCheck {
		t.Errorf("b while its merge check runs = %s/%q, want %s/%s", b.Status, b.Phase, store.TaskRunning, store.PhaseMergeCheck)
	}
	e.mcpRelease(t)
	e.mcpWait(t, done)
	if got := e.status(t, "b").Status; got != store.TaskVerified {
		t.Fatalf("b after its merge check passed = %s, want verified\n%s", got, e.out)
	}
}

func TestFailingMergeCheckReopensWithoutBeingVerified(t *testing.T) {
	t.Parallel()
	e := mergeCheckSetup(t, "false", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/a.go": "package pkg\n"}),
		"b": mcTask(map[string]string{"pkg/b.go": "package pkg\n"}),
	}})
	e.p.Now = func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}
	if out := e.run(t, "b"); out.Status != pipeline.OutcomeReopened {
		t.Fatalf("b = %+v, want %s\n%s", out, pipeline.OutcomeReopened, e.out)
	}
	if got := e.status(t, "b").Status; got != store.TaskPending {
		t.Fatalf("b = %s, want pending", got)
	}
	statuses := (&mcpEnv{mergeCheckEnv: e}).mcpStatuses(t)
	for _, s := range statuses {
		if s[0] == store.TaskVerified {
			t.Fatalf("b status events %v include verified, want none", statuses)
		}
	}
	n := len(statuses)
	if n < 2 || statuses[n-2] != [2]string{store.TaskRunning, store.PhaseMergeCheck} || statuses[n-1][0] != store.TaskPending {
		t.Errorf("b status events %v, want running/%s then pending at the end", statuses, store.PhaseMergeCheck)
	}
}
