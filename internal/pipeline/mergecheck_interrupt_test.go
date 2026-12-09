package pipeline_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestMergeCheckInterruptedBlocksAndRemovesWorktree(t *testing.T) {
	t.Parallel()
	mark := filepath.Join(t.TempDir(), "started")
	e := mergeCheckSetup(t, "touch '"+mark+"' && sleep 60", runner.FakeScript{Tasks: map[string]runner.Script{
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
	deadline := time.Now().Add(time.Minute)
	for {
		if _, err := os.Stat(mark); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the merge check command did not start\n%s", e.out)
		}
		select {
		case err := <-done:
			t.Fatalf("Run of b returned before the merge check command started: %v\n%s", err, e.out)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run of b interrupted during its merge check returned %v, want no error\n%s", err, e.out)
		}
	case <-time.After(time.Minute):
		t.Fatalf("Run of b did not return after it was interrupted\n%s", e.out)
	}
	b := e.status(t, "b")
	if b.Status != store.TaskBlocked || b.Reason != "interrupted" || b.Phase != store.PhaseMergeCheck {
		t.Errorf("b = %s/%q/%q, want blocked/interrupted/%s, not failed", b.Status, b.Reason, b.Phase, store.PhaseMergeCheck)
	}
	e.assertNoMergeCheckWorktree(t)
}
