package pipeline_test

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestBlockedInMergeCheckResumesInMergeCheckAfterRetryBlocked(t *testing.T) {
	t.Parallel()
	e := mcpSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := e.mcpStart(t, ctx)
	cancel()
	e.mcpWait(t, done)
	if b := e.status(t, "b"); b.Status != store.TaskBlocked || b.Phase != store.PhaseMergeCheck {
		t.Fatalf("b after the interrupt = %s/%q, want blocked in %s\n%s", b.Status, b.Phase, store.PhaseMergeCheck, e.out)
	}
	attempts, gates, verdicts := e.mcpWork(t)

	// --retry-blocked puts the task back to pending; the phase it was blocked in is kept.
	if err := e.s.RetryTask(context.Background(), e.id("b")); err != nil {
		t.Fatal(err)
	}
	if b := e.status(t, "b"); b.Status != store.TaskPending {
		t.Fatalf("b after the retry = %s, want pending", b.Status)
	}
	e.p.Cfg.MergeCheckCmd = "true"
	if out := e.run(t, "b"); out.Status != store.TaskVerified {
		t.Fatalf("b resumed = %+v, want verified\n%s", out, e.out)
	}
	a2, g2, v2 := e.mcpWork(t)
	if a2 != attempts || g2 != gates || v2 != verdicts {
		t.Errorf("resumed run recorded attempts/gates/verdicts %d/%d/%d, want %d/%d/%d (only the merge check runs)\n%s",
			a2, g2, v2, attempts, gates, verdicts, e.out)
	}
	e.assertNoMergeCheckWorktree(t)
}
