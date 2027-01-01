package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

// sdwTasks creates an approved goal with the tasks of goalPlan and returns the ids of two.
func sdwTasks(t *testing.T, s *Store) (string, string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "approved", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	return g.ID + "/a", g.ID + "/b"
}

// sdwEvents returns the dead-wait events, oldest first.
func sdwEvents(t *testing.T, s *Store) (tasks []string, data []DeadWaitData) {
	t.Helper()
	rows, err := s.DB().Query(`SELECT goal_id, task_id, data FROM events WHERE kind = 'dead-wait' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var goal, task, raw string
		if err := rows.Scan(&goal, &task, &raw); err != nil {
			t.Fatal(err)
		}
		if want, _ := SplitTaskID(task); goal != want {
			t.Errorf("event of %s has goal %q, want %q", task, goal, want)
		}
		var d DeadWaitData
		if err := json.Unmarshal([]byte(raw), &d); err != nil {
			t.Fatal(err)
		}
		tasks, data = append(tasks, task), append(data, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return tasks, data
}

// sdwRecord records a dead wait and checks whether it was appended.
func sdwRecord(t *testing.T, s *Store, task string, w Wait, text, why string, want bool) {
	t.Helper()
	got, err := s.RecordDeadWait(context.Background(), task, w, text, why)
	if err != nil {
		t.Fatalf("RecordDeadWait(%s): %v", task, err)
	}
	if got != want {
		t.Errorf("RecordDeadWait(%s, %s) = %v, want %v", task, w.Key(), got, want)
	}
}

func TestDeadWaitEventRecordsTheWaitAndLeavesTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	a, _ := sdwTasks(t, s)
	before, err := s.GetTask(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	w := Wait{Kind: WaitPRMerge, Tasks: []string{"g9/x"}, Detail: "d", Limit: 2}
	sdwRecord(t, s, a, w, "waits for g9/x to land", "g9/x was dropped", true)
	tasks, data := sdwEvents(t, s)
	want := []DeadWaitData{{Wait: w, Key: w.Key(), Text: "waits for g9/x to land", Why: "g9/x was dropped"}}
	if !reflect.DeepEqual(tasks, []string{a}) || !reflect.DeepEqual(data, want) {
		t.Errorf("events of %v: %+v, want of %s: %+v", tasks, data, a, want)
	}
	after, err := s.GetTask(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("task changed:\n%+v\n%+v", before, after)
	}
}

func TestDeadWaitEventIsRecordedOncePerTaskAndReference(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a, b := sdwTasks(t, s)
	w := Wait{Kind: WaitCIRun, Head: "abc"}
	sdwRecord(t, s, a, w, "text", "why", true)
	sdwRecord(t, s, a, w, "text", "why", false)
	sdwRecord(t, s, a, w, "other text", "other why", false)
	detailed := w
	detailed.Detail, detailed.Limit = "detail", 3
	sdwRecord(t, s, a, detailed, "text", "why", false)
	sdwRecord(t, s, a, Wait{Kind: WaitCIRun, Head: "def"}, "text", "why", true)
	sdwRecord(t, s, b, w, "text", "why", true)
	if tasks, _ := sdwEvents(t, s); !reflect.DeepEqual(tasks, []string{a, a, b}) {
		t.Errorf("events of %v, want of %s, %s, %s", tasks, a, a, b)
	}
}

func TestDeadWaitEventIsSingleUnderConcurrentCalls(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Two stores stand for two processes.
	stores := []*Store{open(t, path), open(t, path)}
	a, _ := sdwTasks(t, stores[0])
	const calls = 16
	var wg sync.WaitGroup
	start := make(chan struct{})
	wrote := make([]bool, calls)
	errs := make([]error, calls)
	for i := range calls {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			wrote[i], errs[i] = stores[i%2].RecordDeadWait(context.Background(), a, Wait{Kind: WaitPass}, "text", "why")
		}()
	}
	close(start)
	wg.Wait()
	n := 0
	for i := range calls {
		if errs[i] != nil {
			t.Errorf("call %d: %v", i, errs[i])
		}
		if wrote[i] {
			n++
		}
	}
	if tasks, _ := sdwEvents(t, stores[0]); n != 1 || len(tasks) != 1 {
		t.Errorf("%d calls reported a write and %d events exist, want 1 and 1", n, len(tasks))
	}
}

func TestDeadWaitEventIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	sdwOpen := func(root string) *Store { return rmsOpen(t, path, Repo{Root: root}) }
	a, _ := sdwTasks(t, sdwOpen("/work/alpha"))
	beta := sdwOpen("/work/beta")
	var other *OtherRepoError
	if wrote, err := beta.RecordDeadWait(ctx, a, Wait{Kind: WaitPass}, "text", "why"); wrote || !errors.As(err, &other) {
		t.Errorf("task of another repository: %v, %v, want false and an OtherRepoError", wrote, err)
	}
	if wrote, err := beta.RecordDeadWait(ctx, "g9/x", Wait{Kind: WaitPass}, "text", "why"); wrote || !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown task: %v, %v, want false and ErrNotFound", wrote, err)
	}
	if wrote, err := beta.RecordDeadWait(ctx, a, Wait{}, "text", "why"); wrote || err == nil {
		t.Errorf("no wait: %v, %v, want false and an error", wrote, err)
	}
	if tasks, _ := sdwEvents(t, beta); len(tasks) != 0 {
		t.Errorf("refused calls left events of %v", tasks)
	}
}
