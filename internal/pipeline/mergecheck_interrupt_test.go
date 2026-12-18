package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMergeCheckInterruptedBlocksAndRemovesWorktree(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mark := filepath.Join(dir, "started")
	// The check cannot finish by itself: nothing creates dir/never, and the loop only ends
	// when the interrupt kills it (or, should that fail, when the test removes dir).
	check := "touch '" + mark + "' && " + testenv.WaitForFileUntilGoneScript(dir, "never")
	e := mergeCheckSetup(t, check, runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/a.go": "package pkg\n"}),
		"b": mcTask(map[string]string{"pkg/b.go": "package pkg\n"}),
	}})
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := e.p.Run(ctx, e.id("b"))
		done <- err
	}()
	testenv.Eventually(t, "the merge check command to start", func() bool {
		select {
		case err := <-done:
			t.Fatalf("Run of b returned before the merge check command started: %v\n%s", err, e.out)
		default:
		}
		_, err := os.Stat(mark)
		return err == nil
	})
	cancel()
	if err := testenv.Receive(t, "the return of b's interrupted run", done); err != nil {
		t.Fatalf("Run of b interrupted during its merge check returned %v, want no error\n%s", err, e.out)
	}
	b := e.status(t, "b")
	if b.Status != store.TaskBlocked || b.Reason != "interrupted" || b.Phase != store.PhaseMergeCheck {
		t.Errorf("b = %s/%q/%q, want blocked/interrupted/%s, not failed", b.Status, b.Reason, b.Phase, store.PhaseMergeCheck)
	}
	e.assertNoMergeCheckWorktree(t)
}
