package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// mkrMark marks task "a" ready at head and checks the result.
func mkrMark(t *testing.T, s *Store, head string, want bool) {
	t.Helper()
	changed, err := s.MarkReady(context.Background(), "a", head)
	if changed != want || err != nil {
		t.Fatalf("MarkReady(%q) = %v, %v; want %v, nil", head, changed, err, want)
	}
}

// mkrNewEvents checks that the events of task "a" after before are want, as "kind value" with
// the head of a marked-ready event and the status of a task-status event.
func mkrNewEvents(t *testing.T, s *Store, before scsState, want ...string) {
	t.Helper()
	var got []string
	for _, e := range statusEventTasks(t, s, "a")[len(before.events):] {
		switch data := string(e.Data); {
		case e.Kind == "marked-ready":
			got = append(got, e.Kind+" "+strings.TrimSuffix(strings.TrimPrefix(data, `{"head":"`), `"}`))
		case e.Kind == "task-status":
			evs := eventsOfKind(t, s, "a", "task-status")
			last := evs[len(evs)-1]
			if last["phase"] != "" || last["reason"] != "" {
				t.Errorf("task-status event = %v, want an empty phase and reason", last)
			}
			got = append(got, fmt.Sprintf("%s %v", e.Kind, last["status"]))
		default:
			got = append(got, e.Kind)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("new events = %q, want %q", got, want)
	}
}

// mkrUnchanged checks that task "a", its branch and its events are as in before.
func mkrUnchanged(t *testing.T, s *Store, before scsState) {
	t.Helper()
	if after := scsRead(t, s); !reflect.DeepEqual(after, before) {
		t.Errorf("task a changed:\n got %+v\nwant %+v", after, before)
	}
}

// mkrEventCount returns the number of events in the store, of any task.
func mkrEventCount(t *testing.T, s *Store) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMarkReadyMakesAGreenTaskMergeableAtItsPublishedHead(t *testing.T) {
	t.Parallel()
	s := scsTask(t, TaskCIGreen)
	before := scsRead(t, s)
	mkrMark(t, s, scsHead, true)
	after := scsRead(t, s)
	if after.task.Status != TaskMergeable {
		t.Errorf("status = %s, want mergeable", after.task.Status)
	}
	assertApproved(t, s, "a", 1)
	if !reflect.DeepEqual(after.branch, before.branch) {
		t.Errorf("branch = %+v, want it unchanged: %+v", after.branch, before.branch)
	}
	mkrNewEvents(t, s, before, "marked-ready "+scsHead, "task-status mergeable")

	mkrMark(t, s, scsHead, false) // the same head again
	mkrUnchanged(t, s, after)
}

func TestMarkReadyRecordsTheGoalOfTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	id := TaskID(g, "a")
	if _, err := s.MarkReady(ctx, id, scsHead); err != nil {
		t.Fatal(err)
	}
	if e := lastEvent(t, s); e.Kind != "marked-ready" || e.GoalID != g || e.TaskID != id {
		t.Errorf("last event = %+v, want marked-ready of task %s in goal %s", e, id, g)
	}
}

func TestMarkReadyPromotesAGreenTaskAlreadyMarkedAtItsPublishedHead(t *testing.T) {
	t.Parallel()
	s := scsTask(t, TaskCIGreen)
	if _, err := s.AppendEvent(context.Background(), "marked-ready", "", "a", MarkedReadyData{Head: scsHead}); err != nil {
		t.Fatal(err)
	}
	before := scsRead(t, s)
	mkrMark(t, s, scsHead, true)
	if st, _ := taskStatus(t, s, "a"); st != TaskMergeable {
		t.Errorf("status = %s, want mergeable", st)
	}
	assertApproved(t, s, "a", 1)
	mkrNewEvents(t, s, before, "task-status mergeable")
}

func TestMarkReadyOnlyRecordsTheEventWhenTheTaskCannotBecomeMergeable(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ status, head string }{
		{TaskCIGreen, "sha-old"},
		{TaskCIGreen, "head-a"}, // the branch head, which is not published
		{TaskPublished, scsHead},
		{TaskCIRed, scsHead},
		{TaskVerified, scsHead},
		{TaskMergeable, "sha-old"},
	} {
		t.Run(c.status+" "+c.head, func(t *testing.T) {
			t.Parallel()
			s := scsTask(t, c.status)
			before := scsRead(t, s)
			mkrMark(t, s, c.head, false)
			after := scsRead(t, s)
			if !reflect.DeepEqual(after.task, before.task) || !reflect.DeepEqual(after.branch, before.branch) {
				t.Errorf("the task or its branch changed:\n got %+v\nwant %+v", after, before)
			}
			mkrNewEvents(t, s, before, "marked-ready "+c.head)

			mkrMark(t, s, c.head, false) // the same head again
			mkrUnchanged(t, s, after)
		})
	}
}

func TestMarkReadyWritesNothingForABadTaskOrHead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	before := mkrEventCount(t, st.all)
	if changed, err := st.a.MarkReady(ctx, "missing", scsHead); changed || !errors.Is(err, ErrNotFound) {
		t.Errorf("MarkReady(missing) = %v, %v; want false, ErrNotFound", changed, err)
	}
	var other *OtherRepoError
	if changed, err := st.a.MarkReady(ctx, "b-pending", scsHead); changed || !errors.As(err, &other) {
		t.Errorf("A MarkReady(b-pending) = %v, %v; want false, *OtherRepoError", changed, err)
	}
	if n := mkrEventCount(t, st.all); n != before {
		t.Errorf("%d events were written, want none", n-before)
	}

	s := scsTask(t, TaskCIGreen)
	state := scsRead(t, s)
	if changed, err := s.MarkReady(ctx, "a", ""); changed || err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("MarkReady with an empty head = %v, %v; want false and an error that says so", changed, err)
	}
	mkrUnchanged(t, s, state)
}

func TestMarkReadyReportsACorruptMarkedReadyEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := scsTask(t, TaskCIGreen)
	if _, err := s.AppendEvent(ctx, "marked-ready", "", "a", "not an object"); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("task a: corrupt marked-ready event %d", lastEvent(t, s).Seq)
	before := scsRead(t, s)
	if changed, err := s.MarkReady(ctx, "a", scsHead); changed || err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("MarkReady = %v, %v; want false and an error with %q", changed, err, want)
	}
	mkrUnchanged(t, s, before)
}

func TestMarkReadyIsAtomicWithItsEvents(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"marked-ready", "task-status"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s := scsTask(t, TaskCIGreen)
			before := scsRead(t, s)
			failEventInsert(t, s, kind)
			if changed, err := s.MarkReady(context.Background(), "a", scsHead); changed || err == nil {
				t.Errorf("MarkReady = %v, %v; want false and an error", changed, err)
			}
			mkrUnchanged(t, s, before)
		})
	}
}

func TestMarkReadyOfAnOldHeadDoesNotMakeARepublishedTaskMergeable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := scsTask(t, TaskCIGreen)
	mkrMark(t, s, scsHead, true)

	const newHead = "sha-republished"
	br, err := s.GetBranch(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	br.PublishedSHA = newHead
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "a", TaskPublished, "", ""); err != nil {
		t.Fatal(err)
	}
	if changed, err := s.SetCIStatus(ctx, "a", newHead, "success"); !changed || err != nil {
		t.Fatalf("SetCIStatus = %v, %v; want true, nil", changed, err)
	}
	green := scsRead(t, s)
	if green.task.Status != TaskCIGreen {
		t.Fatalf("status = %s after CI passed at the new head, want ci-green", green.task.Status)
	}
	mkrMark(t, s, scsHead, false)
	mkrUnchanged(t, s, green)

	mkrMark(t, s, newHead, true)
	if st, _ := taskStatus(t, s, "a"); st != TaskMergeable {
		t.Errorf("status = %s after the new head was marked ready, want mergeable", st)
	}
	mkrNewEvents(t, s, green, "marked-ready "+newHead, "task-status mergeable")
}
