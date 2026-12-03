package store

import (
	"reflect"
	"strings"
	"testing"
)

func TestNextTaskStatusesExcludesSeedingOnlyEntries(t *testing.T) {
	t.Parallel()
	for from, seeded := range seedingOnlyTransitions {
		next := NextTaskStatuses(from)
		for _, to := range seeded {
			for _, n := range next {
				if n == to {
					t.Errorf("NextTaskStatuses(%s) includes seeding-only %s", from, to)
				}
			}
			if !LegalTaskTransition(from, to) {
				t.Errorf("LegalTaskTransition(%s, %s) = false, want true while seeding is allowed", from, to)
			}
		}
	}
	want := []string{TaskRunning, TaskBlocked, TaskDropped}
	if got := NextTaskStatuses(TaskPending); !reflect.DeepEqual(got, want) {
		t.Fatalf("NextTaskStatuses(pending) = %v, want %v", got, want)
	}
	if got := NextTaskStatuses(TaskLanded); len(got) != 0 {
		t.Fatalf("NextTaskStatuses(landed) = %v, want none", got)
	}
}

func TestNextTaskStatusesReturnsCopy(t *testing.T) {
	t.Parallel()
	got := NextTaskStatuses(TaskPending)
	got[0] = "mutated"
	_ = append(got[:1], "appended")
	if again := NextTaskStatuses(TaskPending); again[0] != TaskRunning || len(again) != 3 {
		t.Fatalf("NextTaskStatuses(pending) after mutation = %v; the table changed", again)
	}
}

func TestTaskStatusPathFindsShortestPath(t *testing.T) {
	t.Parallel()
	cases := []struct {
		from, to string
		want     []string
	}{
		{TaskPending, TaskRunning, []string{TaskRunning}},
		{TaskPending, TaskFailed, []string{TaskRunning, TaskFailed}},
		{TaskPending, TaskVerified, []string{TaskRunning, TaskVerified}},
		{TaskPending, TaskLanded, []string{TaskBlocked, TaskLanded}},
		{TaskPending, TaskPublished, []string{TaskBlocked, TaskPublished}},
		{TaskRunning, TaskDropped, []string{TaskPending, TaskDropped}},
		{TaskFailed, TaskLanded, []string{TaskBlocked, TaskLanded}},
	}
	for _, c := range cases {
		got, err := TaskStatusPath(c.from, c.to)
		if err != nil {
			t.Errorf("TaskStatusPath(%s, %s): %v", c.from, c.to, err)
			continue
		}
		if !reflect.DeepEqual(got, c.want) {
			t.Errorf("TaskStatusPath(%s, %s) = %v, want %v", c.from, c.to, got, c.want)
		}
	}
}

func TestTaskStatusPathSameStatusIsEmpty(t *testing.T) {
	t.Parallel()
	for _, s := range transitionTestStatuses() {
		got, err := TaskStatusPath(s, s)
		if err != nil || got == nil || len(got) != 0 {
			t.Errorf("TaskStatusPath(%s, %s) = %v, %v; want empty path", s, s, got, err)
		}
	}
}

func TestTaskStatusPathUnreachableIsError(t *testing.T) {
	t.Parallel()
	for _, c := range [][2]string{
		{TaskLanded, TaskVerified},
		{TaskLanded, TaskPending},
		{TaskDropped, TaskPending},
		{TaskVerified, TaskDropped + "x"},
		{"bogus", TaskPending},
	} {
		got, err := TaskStatusPath(c[0], c[1])
		if err == nil {
			t.Errorf("TaskStatusPath(%s, %s) = %v, want an error", c[0], c[1], got)
			continue
		}
		for _, name := range c {
			if !strings.Contains(err.Error(), name) && !strings.Contains(err.Error(), "unknown") {
				t.Errorf("error %q names neither %q nor an unknown status", err, name)
			}
		}
	}
	_, err := TaskStatusPath(TaskLanded, TaskVerified)
	if err == nil || !strings.Contains(err.Error(), "landed") || !strings.Contains(err.Error(), "verified") ||
		!strings.Contains(err.Error(), "no chain of allowed transitions") {
		t.Fatalf("TaskStatusPath(landed, verified) error = %v, want one naming both and saying no chain connects them", err)
	}
}
