package keeper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// ncrPushedAt is when g1/a's latest task-published event was recorded.
func ncrPushedAt(t *testing.T, e *ciFixEnv) time.Time {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == "task-published" {
			return evs[i].At
		}
	}
	t.Fatal("no task-published event for " + taskID)
	return time.Time{}
}

func ncrLines(e *ciFixEnv) int {
	return strings.Count(e.out.String(), taskID+": no CI run since the push at ")
}

func TestKeeperNoCIRunIsNotPendingPastTheGrace(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "none")
	grace := e.o.Cfg.CIStartGrace.Duration
	pushed := ncrPushedAt(t, e)

	e.now = pushed.Add(grace / 2)
	res := e.ciPass(t)
	if len(res.NoCI) != 0 || ncrLines(e) != 0 {
		t.Fatalf("within the grace: NoCI = %+v, log lines = %d; want none\n%s", res.NoCI, ncrLines(e), e.out)
	}
	karWantStatus(t, e.env, taskID, store.TaskPublished)

	e.now = pushed.Add(grace + 2*ciFixInterval)
	res = e.ciPass(t)
	if len(res.NoCI) != 1 || res.NoCI[0].TaskID != taskID || res.NoCI[0].SHA != e.ciFixPublished(t) {
		t.Fatalf("past the grace: NoCI = %+v, want %s", res.NoCI, taskID)
	}
	e.now = e.now.Add(2 * ciFixInterval)
	res = e.ciPass(t)
	if len(res.NoCI) != 1 {
		t.Errorf("second pass NoCI = %+v, want the task again", res.NoCI)
	}
	if n := ncrLines(e); n != 1 {
		t.Errorf("no-CI log lines = %d, want 1\n%s", n, e.out)
	}
	if !strings.Contains(e.out.String(), "`mill task republish "+taskID+"`") {
		t.Errorf("log does not name the republish command:\n%s", e.out)
	}

	e.ciFixScript(t, "success")
	e.now = e.now.Add(2 * ciFixInterval)
	res = e.ciPass(t)
	if len(res.NoCI) != 0 {
		t.Errorf("after the CI result NoCI = %+v, want none", res.NoCI)
	}
	karWantStatus(t, e.env, taskID, store.TaskMergeable)
}
