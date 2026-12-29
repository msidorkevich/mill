package goalstatus

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func task(id, status string) store.Task {
	return store.Task{Spec: taskspec.Spec{ID: id}, Status: status}
}

func TestShown(t *testing.T) {
	live := map[string]store.TaskClaim{"g1/b": {}}
	tests := []struct {
		name       string
		goal       store.Goal
		tasks      []store.Task
		claims     map[string]store.TaskClaim
		served     bool
		wantStatus string
		wantReason string
	}{
		{"ApprovedWithLiveClaimIsRunning", store.Goal{Status: "approved"}, []store.Task{task("g1/a", "pending"), task("g1/b", "running")}, live, false, "running", ""},
		{"BlockedWithoutBlockedTasksOrRunIsApproved", store.Goal{Status: "blocked", Reason: "old"}, []store.Task{task("g1/a", "pending")}, nil, false, "approved", ""},
		{"RunningWithoutLiveWorkIsApproved", store.Goal{Status: "running"}, []store.Task{task("g1/a", "pending")}, nil, false, "approved", ""},
		{"BlockedTaskKeepsStoredReason", store.Goal{Status: "approved", Reason: "stored"}, []store.Task{task("g1/a", "blocked")}, nil, false, "blocked", "stored"},
		{"BlockedTaskEmptyReasonNamesTask", store.Goal{Status: "running"}, []store.Task{task("g1/a", "blocked")}, nil, false, "blocked", "g1/a blocked"},
		{"BlockedTaskWithLiveClaimIsRunningNamingBlocked", store.Goal{Status: "blocked", Reason: "stored"}, []store.Task{task("g1/a", "blocked"), task("g1/b", "running")}, live, false, "running", "g1/a blocked"},
		{"ServedWithUnsettledTasksIsRunning", store.Goal{Status: "approved"}, []store.Task{task("g1/a", "published")}, nil, true, "running", ""},
		{"ServedWithAllSettledIsNotRunning", store.Goal{Status: "running"}, []store.Task{task("g1/a", "landed")}, nil, true, "approved", ""},
		{"ApprovedNotServedStaysApproved", store.Goal{Status: "approved"}, []store.Task{task("g1/a", "pending")}, nil, false, "approved", ""},
		{"DraftAsStored", store.Goal{Status: "draft", Reason: "r"}, []store.Task{task("g1/b", "running")}, live, true, "draft", "r"},
		{"DoneAsStored", store.Goal{Status: "done", Reason: "r"}, []store.Task{task("g1/a", "blocked")}, live, true, "done", "r"},
		{"LandedAsStored", store.Goal{Status: "landed"}, []store.Task{task("g1/b", "running")}, live, true, "landed", ""},
		{"DroppedAsStored", store.Goal{Status: "dropped", Reason: "r"}, []store.Task{task("g1/a", "blocked")}, live, true, "dropped", "r"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, r := Shown(tt.goal, tt.tasks, tt.claims, tt.served)
			if s != tt.wantStatus || r != tt.wantReason {
				t.Errorf("Shown = %q, %q; want %q, %q", s, r, tt.wantStatus, tt.wantReason)
			}
		})
	}
}
