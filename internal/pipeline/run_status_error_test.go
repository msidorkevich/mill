package pipeline

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

var statusErrCause = errors.New("the agent slot broke")

// statusErrSlot fails the run when it asks for an agent, after closing the store so that
// nothing more can be recorded or read.
type statusErrSlot struct{ store *store.Store }

func (s statusErrSlot) Acquire(context.Context) error {
	return errors.Join(statusErrCause, s.store.Close())
}

func (statusErrSlot) Release() {}

func TestRunReportsStatusAndUsageFailuresWithTheOriginalError(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{}, nil)
	e.task(t, "unrecorded")
	out, err := e.p.Run(WithAgentSlot(context.Background(), statusErrSlot{e.p.Store}), "unrecorded")
	if !errors.Is(err, statusErrCause) {
		t.Fatalf("Run error = %v, want it to wrap the original failure", err)
	}
	for _, want := range []string{
		statusErrCause.Error(),
		"record status failed for task unrecorded: ",
		"read usage for task unrecorded: ",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Run error = %q, want it to contain %q", err, want)
		}
	}
	if out.Status != store.TaskFailed || !strings.Contains(out.Reason, statusErrCause.Error()) {
		t.Fatalf("outcome = %+v", out)
	}
}
