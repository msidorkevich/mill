package cistatus_test

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
)

// rccStatus is a pending status whose checks are checks.
func rccStatus(checks ...hook.StatusCheck) hook.Status {
	return hook.Status{Schema: hook.StatusSchema, State: "pending", Checks: checks}
}

// rccRecord runs RecordIfChanged for taskID at sha and checks whether it recorded.
func (e *ciEnv) rccRecord(taskID, sha string, st hook.Status, wantRecorded bool) {
	e.t.Helper()
	recorded, err := cistatus.RecordIfChanged(context.Background(), e.s, taskID, sha, st)
	if err != nil {
		e.t.Fatal(err)
	}
	if recorded != wantRecorded {
		e.t.Errorf("RecordIfChanged recorded = %v, want %v", recorded, wantRecorded)
	}
}

// rccEvents counts the ci-status event rows of taskID.
func (e *ciEnv) rccEvents(taskID string) int {
	e.t.Helper()
	evs, err := e.s.TaskEvents(context.Background(), taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == cistatus.Event {
			n++
		}
	}
	return n
}

func TestRecordCheckCancelledNoRunnerWithSameState(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.ciPublish("g1/a")
	e.rccRecord("g1/a", sha, rccStatus(hook.StatusCheck{Name: "test", State: "pending"}), true)
	e.rccRecord("g1/a", sha, rccStatus(hook.StatusCheck{Name: "test", State: "pending", Cancelled: hook.CancelledNoRunner}), true)
	if n := e.rccEvents("g1/a"); n != 2 {
		t.Fatalf("ci-status events = %d, want 2", n)
	}
	rec, found, err := cistatus.Latest(context.Background(), e.s, "g1/a")
	if err != nil || !found {
		t.Fatalf("Latest = %v, %v", found, err)
	}
	if len(rec.Checks) != 1 || rec.Checks[0].Cancelled != hook.CancelledNoRunner {
		t.Errorf("latest checks = %+v, want one check cancelled %s", rec.Checks, hook.CancelledNoRunner)
	}
}

func TestRecordCheckAddedOrStateChangedWithSameState(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.ciPublish("g1/a")
	unit := hook.StatusCheck{Name: "unit", State: "pending"}
	lint := hook.StatusCheck{Name: "lint", State: "pending"}
	e.rccRecord("g1/a", sha, rccStatus(unit), true)
	e.rccRecord("g1/a", sha, rccStatus(unit, lint), true)
	if n := e.rccEvents("g1/a"); n != 2 {
		t.Fatalf("ci-status events after a check was added = %d, want 2", n)
	}
	lint.State = "success"
	e.rccRecord("g1/a", sha, rccStatus(lint, unit), true)
	if n := e.rccEvents("g1/a"); n != 3 {
		t.Fatalf("ci-status events after a check changed state = %d, want 3", n)
	}
	e.rccRecord("g1/a", sha, rccStatus(lint), true)
	if n := e.rccEvents("g1/a"); n != 4 {
		t.Fatalf("ci-status events after a check was removed = %d, want 4", n)
	}
}

func TestRecordIdenticalStatusOnce(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.ciPublish("g1/a")
	st := rccStatus(hook.StatusCheck{Name: "unit", State: "pending"}, hook.StatusCheck{Name: "lint", State: "success"})
	e.rccRecord("g1/a", sha, st, true)
	e.rccRecord("g1/a", sha, st, false)
	// The same checks in another order are the same status.
	e.rccRecord("g1/a", sha, rccStatus(st.Checks[1], st.Checks[0]), false)
	if n := e.rccEvents("g1/a"); n != 1 {
		t.Fatalf("ci-status events = %d, want 1", n)
	}
}

func TestRecordIgnoresCheckURLSummaryAndLog(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.ciPublish("g1/a")
	e.rccRecord("g1/a", sha, rccStatus(hook.StatusCheck{Name: "unit", State: "pending", URL: "https://ci/1", Summary: "queued", Log: "a"}), true)
	e.rccRecord("g1/a", sha, rccStatus(hook.StatusCheck{Name: "unit", State: "pending", URL: "https://ci/2", Summary: "running", Log: "b"}), false)
	if n := e.rccEvents("g1/a"); n != 1 {
		t.Fatalf("ci-status events = %d, want 1", n)
	}
}

func TestRecordWhenLatestChecksCannotBeRead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		data map[string]any
	}{
		{"missing", map[string]any{"sha": "", "state": "pending", "url": ""}},
		{"unreadable", map[string]any{"sha": "", "state": "pending", "url": "", "checks": "not a list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := ciSetup(t)
			sha := e.ciPublish("g1/a")
			tc.data["sha"] = sha
			if _, err := e.s.AppendEvent(context.Background(), cistatus.Event, "g1", "g1/a", tc.data); err != nil {
				t.Fatal(err)
			}
			e.rccRecord("g1/a", sha, rccStatus(), true)
			if n := e.rccEvents("g1/a"); n != 2 {
				t.Fatalf("ci-status events = %d, want 2", n)
			}
		})
	}
}
