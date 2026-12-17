package pipeline_test

import (
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestMergeCheckIncludesCIGreenAndCIRedSiblings(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			e := mergeCheckSetup(t, "test ! -f pkg/a.txt || test ! -f pkg/b.txt", runner.FakeScript{Tasks: map[string]runner.Script{
				"a": mcTask(map[string]string{"pkg/a.txt": "a\n"}),
				"b": mcTask(map[string]string{"pkg/b.txt": "b\n"}),
			}})
			e.run(t, "a")
			storetest.SetStatus(t, e.s, e.id("a"), status)
			if out := e.run(t, "b"); out.Status != pipeline.OutcomeReopened {
				t.Fatalf("b outcome = %+v, want %s with the %s sibling\n%s", out, pipeline.OutcomeReopened, status, e.out)
			}
			if got := e.events(t, "b", pipeline.MergeCheckFailedEvent); len(got) != 1 {
				t.Errorf("merge-check-failed events = %s, want one", got)
			}
		})
	}
}
