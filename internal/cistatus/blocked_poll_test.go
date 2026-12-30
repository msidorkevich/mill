package cistatus_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// cbpBlock publishes taskID and blocks it until CI is green (kind ci-green) or plainly.
func (e *ciEnv) cbpBlock(taskID string, ciGreen bool) string {
	e.t.Helper()
	sha := e.ciPublish(taskID)
	ctx := context.Background()
	// The shared setup opens the store without a repository; tasks belong to e.root here.
	if _, err := e.s.DB().Exec(`UPDATE tasks SET repo_root = ? WHERE id = ?`, e.root, taskID); err != nil {
		e.t.Fatal(err)
	}
	var err error
	if ciGreen {
		err = e.s.BlockWithClear(ctx, taskID, "CI failed again", store.BlockClear{Kind: store.ClearCIGreen, Ref: sha})
	} else {
		err = e.s.BlockWithClear(ctx, taskID, "plain", store.BlockClear{})
	}
	if err != nil {
		e.t.Fatal(err)
	}
	return sha
}

func TestPollBlockedRecordsChangedStatusOfCIGreenBlockedTask(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.cbpBlock("g1/a", true)
	e.ciScript("g1/a", "failure", "")
	changes, ran := e.ciPoll("")
	if !reflect.DeepEqual(ran, []string{"g1/a"}) || len(changes) != 1 || changes[0].State != "failure" || changes[0].SHA != sha {
		t.Fatalf("ran %v, changes %+v; want one failure at %s for g1/a", ran, changes, sha)
	}
	if n := len(e.ciEvents("ci-status", "g1/a")); n != 1 {
		t.Fatalf("ci-status events = %d, want 1", n)
	}
	// An unchanged result is not recorded again.
	e.advance(interval)
	if changes, _ := e.ciPoll(""); len(changes) != 0 {
		t.Fatalf("changes = %+v, want none", changes)
	}
	e.ciScript("g1/a", "success", "")
	e.advance(interval)
	if changes, _ := e.ciPoll(""); len(changes) != 1 || changes[0].State != "success" || changes[0].Previous != "failure" {
		t.Fatalf("changes = %+v, want success after failure", changes)
	}
}

func TestPollBlockedSuccessLeavesTaskBlocked(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	e.cbpBlock("g1/a", true)
	e.ciScript("g1/a", "success", "")
	if changes, _ := e.ciPoll(""); len(changes) != 1 {
		t.Fatalf("changes = %+v, want one", changes)
	}
	e.rcsWantStatus("g1/a", store.TaskBlocked)
}

func TestPollBlockedWithoutCIGreenConditionIsNotPolled(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	e.cbpBlock("g1/a", false)
	e.ciScript("g1/a", "success", "")
	changes, ran := e.ciPoll("")
	if len(changes) != 0 || len(ran) != 0 {
		t.Fatalf("ran %v, changes %+v; want neither", ran, changes)
	}
	e.rcsWantStatus("g1/a", store.TaskBlocked)
}

func TestPollBlockedOfOtherGoalIsNotPolledAndPublishedStillIs(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	e.cbpBlock("g1/a", true)
	e.ciPublish("g1/b")
	e.ciScript("g1/a", "success", "")
	e.ciScript("g1/b", "success", "")
	if _, ran := e.ciPoll("other"); len(ran) != 0 {
		t.Fatalf("ran %v for another goal, want none", ran)
	}
	changes, ran := e.ciPoll("g1")
	if !reflect.DeepEqual(ran, []string{"g1/b", "g1/a"}) || len(changes) != 2 {
		t.Fatalf("ran %v, changes %+v; want published g1/b then blocked g1/a", ran, changes)
	}
	e.rcsWantStatus("g1/b", store.TaskCIGreen)
	e.rcsWantStatus("g1/a", store.TaskBlocked)
}
