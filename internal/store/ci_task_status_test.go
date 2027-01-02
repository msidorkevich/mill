package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// scsHead is the published head of the tasks scsTask creates.
const scsHead = "sha-published"

// scsTask returns a store with the approved task "a" in status, published at scsHead.
func scsTask(t *testing.T, status string) *Store {
	t.Helper()
	s := newStore(t)
	fixerReturnApproved(t, s, "a", status, scsHead)
	return s
}

// scsState is everything a CI result could change: the task, its branch and its events.
type scsState struct {
	task   Task
	branch Branch
	events []Event
}

func scsRead(t *testing.T, s *Store) scsState {
	t.Helper()
	br, err := s.GetBranch(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return scsState{fixerReturnGet(t, s, "a"), br, statusEventTasks(t, s, "a")}
}

// scsUnchanged applies a CI result to task "a" and checks that it changes nothing.
func scsUnchanged(t *testing.T, s *Store, sha, state string) {
	t.Helper()
	before := scsRead(t, s)
	changed, err := s.SetCIStatus(context.Background(), "a", sha, state)
	if changed || err != nil {
		t.Errorf("SetCIStatus(%q, %q) on a %s task = %v, %v; want false, nil", sha, state, before.task.Status, changed, err)
	}
	if after := scsRead(t, s); !reflect.DeepEqual(after, before) {
		t.Errorf("SetCIStatus(%q, %q) on a %s task changed it:\n got %+v\nwant %+v", sha, state, before.task.Status, after, before)
	}
}

func TestSetCIStatusFollowsTheResultAtThePublishedHead(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ from, state, want string }{
		{TaskPublished, "success", TaskCIGreen},
		{TaskCIRed, "success", TaskCIGreen},
		{TaskPublished, "failure", TaskCIRed},
		{TaskCIGreen, "failure", TaskCIRed},
		{TaskMergeable, "failure", TaskCIRed},
	} {
		t.Run(c.from+" "+c.state, func(t *testing.T) {
			t.Parallel()
			s := scsTask(t, c.from)
			before := scsRead(t, s)
			changed, err := s.SetCIStatus(context.Background(), "a", scsHead, c.state)
			if !changed || err != nil {
				t.Fatalf("SetCIStatus = %v, %v; want true, nil", changed, err)
			}
			after := scsRead(t, s)
			if after.task.Status != c.want {
				t.Errorf("status = %s, want %s", after.task.Status, c.want)
			}
			assertApproved(t, s, "a", 1)
			if !reflect.DeepEqual(after.branch, before.branch) {
				t.Errorf("branch = %+v, want it unchanged: %+v", after.branch, before.branch)
			}
			if n := len(after.events) - len(before.events); n != 1 {
				t.Fatalf("%d new events, want 1", n)
			}
			evs := eventsOfKind(t, s, "a", "task-status")
			want := map[string]any{"status": c.want, "phase": "", "reason": ""}
			if last := after.events[len(after.events)-1]; last.Kind != "task-status" || !reflect.DeepEqual(evs[len(evs)-1], want) {
				t.Errorf("new event = %s %v, want task-status %v", last.Kind, evs[len(evs)-1], want)
			}
			scsUnchanged(t, s, scsHead, c.state) // the same result again
		})
	}
}

func TestSetCIStatusKeepsAMergeableTaskWhenCIPassesAtThePublishedHead(t *testing.T) {
	t.Parallel()
	scsUnchanged(t, scsTask(t, TaskMergeable), scsHead, "success")
}

func TestSetCIStatusIgnoresAResultForAnotherHead(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := scsTask(t, status)
		for _, sha := range []string{"sha-old", "head-a", ""} {
			scsUnchanged(t, s, sha, "success")
			scsUnchanged(t, s, sha, "failure")
		}
	})
}

func TestSetCIStatusIgnoresAnEmptySHAWhenNoPublishedHeadIsRecorded(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	fixerReturnApproved(t, s, "a", TaskPublished, "")
	scsUnchanged(t, s, "", "success")
}

func TestSetCIStatusIgnoresAStateThatIsNotFinal(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := scsTask(t, status)
		for _, state := range []string{"pending", "none", ""} {
			scsUnchanged(t, s, scsHead, state)
		}
	})
}

func TestSetCIStatusIgnoresATaskThatIsNotPublished(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskPending, TaskRunning, TaskVerified, TaskBlocked, TaskFailed, TaskLanded, TaskDropped} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := scsTask(t, status)
			scsUnchanged(t, s, scsHead, "success")
			scsUnchanged(t, s, scsHead, "failure")
		})
	}
}

func TestSetCIStatusReportsAMissingTaskAndAnotherRepositorysTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	if changed, err := st.a.SetCIStatus(ctx, "missing", scsHead, "success"); changed || !errors.Is(err, ErrNotFound) {
		t.Errorf("SetCIStatus(missing) = %v, %v; want false, ErrNotFound", changed, err)
	}
	var other *OtherRepoError
	if changed, err := st.a.SetCIStatus(ctx, "b-pending", scsHead, "success"); changed || !errors.As(err, &other) {
		t.Errorf("A SetCIStatus(b-pending) = %v, %v; want false, *OtherRepoError", changed, err)
	}
}

func TestSetTaskStatusReturnsACITaskToPublishedAfterSetCIStatus(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"success", "failure"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := scsTask(t, TaskPublished)
			if changed, err := s.SetCIStatus(ctx, "a", scsHead, state); !changed || err != nil {
				t.Fatalf("SetCIStatus = %v, %v; want true, nil", changed, err)
			}
			before := len(statusEventTasks(t, s, "a"))
			if err := s.SetTaskStatus(ctx, "a", TaskPublished, "", ""); err != nil {
				t.Fatal(err)
			}
			if st, _ := taskStatus(t, s, "a"); st != TaskPublished {
				t.Errorf("status = %s, want published", st)
			}
			evs := eventsOfKind(t, s, "a", "task-status")
			if n := len(statusEventTasks(t, s, "a")) - before; n != 1 || evs[len(evs)-1]["status"] != TaskPublished {
				t.Errorf("%d new events, last task-status %v; want one to published", n, evs[len(evs)-1])
			}
		})
	}
}
