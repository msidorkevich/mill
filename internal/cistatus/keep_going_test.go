package cistatus_test

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestPollGoesOnAfterAFailingTask(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	ctx := context.Background()
	e.ciPublish("g1/a")
	e.ciPublish("g1/c")
	// a's recorded CI status is corrupt; b has no task-published event.
	if _, err := e.s.AppendEvent(ctx, cistatus.Event, "g1", "g1/a", "corrupt"); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.s, "g1/b", store.TaskPublished)
	e.ciScript("g1/c", "success", "")
	o := cistatus.Options{Store: e.s, Cfg: e.cfg, Root: e.root, Out: &e.out, Stderr: &e.errOut, Now: e.clock}

	changes, err := cistatus.Poll(ctx, o)
	if len(changes) != 1 || changes[0].TaskID != "g1/c" || len(e.ciEvents(cistatus.Event, "g1/c")) != 1 {
		t.Errorf("changes = %+v, want g1/c's", changes)
	}
	if err == nil {
		t.Fatal("no error for the failing tasks")
	}
	for _, want := range []string{"of g1/a: ", "task g1/b is published but"} {
		if strings.Count(err.Error(), want) != 1 {
			t.Errorf("error %q does not say %q once", err, want)
		}
	}
	if e.errOut.Len() != 0 || strings.Contains(e.out.String(), "g1/a") {
		t.Errorf("Poll printed the failures: out %q, stderr %q", &e.out, &e.errOut)
	}

	failed, rest := cistatus.ReportFailures(ctx, err, &e.errOut, nil)
	if rest != nil || len(failed) != 2 || strings.Count(e.errOut.String(), "\n") != 2 {
		t.Errorf("ReportFailures = %v, %v; wrote %q, want one line for each of the two tasks", failed, rest, &e.errOut)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cistatus.Poll(cancelled, o); err == nil {
		t.Error("a cancelled poll reported success")
	} else if _, rest := cistatus.ReportFailures(cancelled, err, &e.errOut, nil); rest == nil {
		t.Error("a pass would go on after a cancelled poll")
	}
}
