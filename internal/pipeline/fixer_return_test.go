package pipeline_test

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestFixerReturnClearedWhenMergeCheckReopensFixerRun(t *testing.T) {
	t.Parallel()
	e := mergeCheckSetup(t, "true", runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 1\n"}),
		// b's first run touches no file of a; its fixer's change clashes with a.
		"b": {
			runner.RoleImplementer: {
				mcImpl(map[string]string{"pkg/b.go": "package pkg\n"}),
				mcImpl(map[string]string{"pkg/x.go": "package pkg\n\nconst X = 2\n"}),
			},
			runner.RoleVerifier: {mcPass(), mcPass()},
		},
	}})
	for _, id := range []string{"a", "b"} {
		if out := e.run(t, id); out.Status != store.TaskVerified {
			t.Fatalf("%s = %+v, want verified\n%s", id, out, e.out)
		}
	}
	out, err := e.p.Run(pipeline.WithAttemptOrigin(context.Background(), store.OriginKeepFix), e.id("b"))
	if err != nil {
		t.Fatalf("fixer run of b: %v\n%s", err, e.out)
	}
	if out.Status != pipeline.OutcomeReopened {
		t.Fatalf("fixer run of b = %+v, want %s\n%s", out, pipeline.OutcomeReopened, e.out)
	}
	if b := e.status(t, "b"); b.Status != store.TaskPending || b.ReturnStatus != "" || b.Approved {
		t.Errorf("b = %s return_status=%q approved=%v; want pending with no return_status, not approved",
			b.Status, b.ReturnStatus, b.Approved)
	}
}
