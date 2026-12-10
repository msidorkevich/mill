package store

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/taskspec"
)

// holdsStore opens a store whose claims are alive while their owner is in live.
func holdsStore(t *testing.T, live *liveSet) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
		Now:        func() time.Time { return fixed },
		ClaimAlive: live.alive,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// holdsTasks creates the tasks ids and the dependencies deps ({task, depends_on}).
func holdsTasks(t *testing.T, s *Store, ids []string, deps [][2]string) {
	t.Helper()
	ctx := context.Background()
	for _, id := range ids {
		if err := s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Size: "S"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range deps {
		if _, err := s.db.ExecContext(ctx, `INSERT INTO deps (task_id, depends_on) VALUES (?, ?)`, d[0], d[1]); err != nil {
			t.Fatal(err)
		}
	}
}

// holdsGoalTasks creates goal g with the tasks ids (local ids) and deps between them.
func holdsGoalTasks(t *testing.T, s *Store, ids []string, deps [][2]string) {
	t.Helper()
	if _, err := s.db.ExecContext(context.Background(), `INSERT INTO goals (id, title, status, created_at, updated_at)
		VALUES ('g', 'g', 'approved', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	var full []string
	for _, id := range ids {
		full = append(full, "g/"+id)
	}
	var fullDeps [][2]string
	for _, d := range deps {
		fullDeps = append(fullDeps, [2]string{"g/" + d[0], "g/" + d[1]})
	}
	holdsTasks(t, s, full, fullDeps)
	for _, id := range full {
		if _, err := s.db.ExecContext(context.Background(), `UPDATE tasks SET goal_id = 'g' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}
}

type holdsState struct{ status, heldBy, returnStatus string }

func holdsGet(t *testing.T, s *Store, id string) holdsState {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return holdsState{tk.Status, tk.HeldBy, tk.ReturnStatus}
}

func holdsWant(t *testing.T, s *Store, want map[string]holdsState) {
	t.Helper()
	for id, w := range want {
		if got := holdsGet(t, s, id); got != w {
			t.Errorf("%s = %+v, want %+v", id, got, w)
		}
	}
}

func TestRejectHoldsDescendantsAsState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "c"}, [][2]string{{"b", "a"}, {"c", "b"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/b", TaskVerified)
	res, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: wrong")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Held, []string{"g/b", "g/c"}) || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v, want held [g/b g/c], none skipped", res)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskBlocked, "g/a", ""},
		"g/b": {TaskBlocked, "g/a", TaskVerified},
		"g/c": {TaskBlocked, "g/a", ""},
	})
	if tk, _ := s.GetTask(ctx, "g/b"); tk.Reason != "on hold: dependency g/a was rejected" {
		t.Fatalf("g/b reason = %q", tk.Reason)
	}
}

func TestRejectKeepsReturnStatusOfTaskHeldByAnotherRejection(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "c"}, [][2]string{{"b", "a"}, {"c", "b"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/b", TaskVerified)
	storeSeedStatus(t, s, "g/c", TaskPublished)
	if _, err := s.RejectTask(ctx, Claimer{}, "g/b", "rejected: b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: a"); err != nil {
		t.Fatal(err)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskBlocked, "g/a", ""},
		"g/b": {TaskBlocked, "g/b", ""},
		"g/c": {TaskBlocked, "g/a", TaskPublished},
	})
	// Reopening a re-holds c by b, the other rejected dependency, keeping its return status.
	released, err := s.ReopenRejected(ctx, "g/a")
	if err != nil || len(released) != 0 {
		t.Fatalf("reopen g/a = %v, %v; want nothing released", released, err)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskPending, "", ""},
		"g/b": {TaskBlocked, "g/b", ""},
		"g/c": {TaskBlocked, "g/b", TaskPublished},
	})
	released, err = s.ReopenRejected(ctx, "g/b")
	if err != nil || !slices.Equal(released, []string{"g/c"}) {
		t.Fatalf("reopen g/b = %v, %v; want [g/c]", released, err)
	}
	holdsWant(t, s, map[string]holdsState{"g/c": {TaskPublished, "", ""}})
}

func TestRejectSkipsDescendantClaimedByLivePipeline(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	s := holdsStore(t, live)
	holdsGoalTasks(t, s, []string{"a", "b", "c", "d"}, [][2]string{{"b", "a"}, {"c", "a"}, {"d", "a"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	pipeline := NewClaimerFor("run", []string{"mill", "run"})
	live.set(pipeline.Owner, true)
	gone := NewClaimerFor("run", []string{"mill", "run"})
	caller := NewClaimerFor("review", []string{"mill", "review"})
	live.set(caller.Owner, true)
	for c, ids := range map[*Claimer][]string{&pipeline: {"g/b"}, &gone: {"g/c"}, &caller: {"g/a", "g/d"}} {
		if err := s.ClaimTasks(ctx, *c, ids); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"g/b", "g/c", "g/d"} {
		storeSeedStatus(t, s, id, TaskRunning)
	}
	res, err := s.RejectTask(ctx, caller, "g/a", "rejected: wrong")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.Skipped, []string{"g/b"}) || !slices.Equal(res.Held, []string{"g/c", "g/d"}) {
		t.Fatalf("result = %+v, want g/b skipped, g/c and g/d held", res)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/b": {TaskRunning, "", ""},
		"g/c": {TaskBlocked, "g/a", ""},
		"g/d": {TaskBlocked, "g/a", ""},
	})
}

func TestResetGoalTasksSkipsRejectedAndHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "x"}, [][2]string{{"b", "a"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/x", TaskBlocked)
	if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: wrong"); err != nil {
		t.Fatal(err)
	}
	ids, err := s.ResetGoalTasks(ctx, "g", []string{TaskBlocked, TaskFailed}, "", "retried")
	if err != nil || !slices.Equal(ids, []string{"g/x"}) {
		t.Fatalf("ResetGoalTasks = %v, %v; want [g/x]", ids, err)
	}
	// A matching onlyReason does not reset a held task either.
	ids, err = s.ResetGoalTasks(ctx, "g", []string{TaskBlocked}, "on hold: dependency g/a was rejected", "retried")
	if err != nil || len(ids) != 0 {
		t.Fatalf("ResetGoalTasks by reason = %v, %v; want none", ids, err)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskBlocked, "g/a", ""},
		"g/b": {TaskBlocked, "g/a", ""},
		"g/x": {TaskPending, "", ""},
	})
}

func TestReopenRejectedReleasesHolds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "c"}, [][2]string{{"b", "a"}, {"c", "b"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/b", TaskVerified)
	if err := s.SaveBranch(ctx, Branch{TaskID: "g/a", Name: "mill/g/a", Base: "main", BaseSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: wrong"); err != nil {
		t.Fatal(err)
	}
	released, err := s.ReopenRejected(ctx, "g/a")
	if err != nil || !slices.Equal(released, []string{"g/b", "g/c"}) {
		t.Fatalf("ReopenRejected = %v, %v; want [g/b g/c]", released, err)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskPending, "", ""},
		"g/b": {TaskVerified, "", ""},
		"g/c": {TaskPending, "", ""},
	})
	if b, err := s.GetBranch(ctx, "g/a"); err != nil || b.Name != "mill/g/a" {
		t.Fatalf("branch of g/a = %+v, %v; want it kept", b, err)
	}
	evs, err := s.TaskEvents(ctx, "g/b")
	if err != nil {
		t.Fatal(err)
	}
	if last := evs[len(evs)-1]; last.Kind != "task-status" || !strings.Contains(string(last.Data), `"status":"verified"`) {
		t.Fatalf("last event of g/b = %+v, want task-status verified", last)
	}
}

func TestReopenRefusesTaskNotRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "x"}, [][2]string{{"b", "a"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/x", TaskBlocked)
	if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: wrong"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"g/b", "g/x"} {
		before := holdsGet(t, s, id)
		_, err := s.ReopenRejected(ctx, id)
		if err == nil || !strings.Contains(err.Error(), "not rejected") {
			t.Fatalf("ReopenRejected(%s) = %v, want a not-rejected refusal", id, err)
		}
		if after := holdsGet(t, s, id); after != before {
			t.Fatalf("%s changed: %+v -> %+v", id, before, after)
		}
	}
	if _, err := s.ReopenRejected(ctx, "g/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReopenRejected(missing) = %v, want ErrNotFound", err)
	}
}

func TestRetryTaskRefusesRejectedAndHeld(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a", "b", "x", "y", "p"}, [][2]string{{"b", "a"}})
	storeSeedStatus(t, s, "g/a", TaskVerified)
	storeSeedStatus(t, s, "g/x", TaskBlocked)
	storeSeedStatus(t, s, "g/y", TaskFailed)
	if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected: wrong"); err != nil {
		t.Fatal(err)
	}
	if err := s.RetryTask(ctx, "g/a"); !errors.Is(err, ErrTaskRejected) {
		t.Fatalf("RetryTask(rejected) = %v, want ErrTaskRejected", err)
	}
	if err := s.RetryTask(ctx, "g/b"); !errors.Is(err, ErrTaskHeld) || !strings.Contains(err.Error(), "g/a") {
		t.Fatalf("RetryTask(held) = %v, want ErrTaskHeld naming g/a", err)
	}
	if err := s.RetryTask(ctx, "g/p"); err == nil || !strings.Contains(err.Error(), TaskPending) {
		t.Fatalf("RetryTask(pending) = %v, want a refusal naming the status", err)
	}
	if err := s.RetryTask(ctx, "g/x"); err != nil {
		t.Fatal(err)
	}
	holdsWant(t, s, map[string]holdsState{
		"g/a": {TaskBlocked, "g/a", ""},
		"g/b": {TaskBlocked, "g/a", ""},
		"g/x": {TaskPending, "", ""},
		"g/y": {TaskFailed, "", ""},
	})
	if err := s.RetryTask(ctx, "g/y"); err != nil {
		t.Fatal(err)
	}
	holdsWant(t, s, map[string]holdsState{"g/y": {TaskPending, "", ""}})
}

func TestMigrationAddsHoldColumnsWithoutLoss(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "ADD COLUMN held_by") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive || !strings.Contains(migrations[i].SQL, "ADD COLUMN return_status") {
		t.Fatalf("no additive migration adds held_by and return_status (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.CreateTask(ctx, taskspec.Spec{ID: "t1", Title: "old task", Kind: "implement", Spec: "s", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	// The block as a mill of that schema wrote it (today's writers need later columns).
	if _, err := old.DB().ExecContext(ctx, `UPDATE tasks SET status = 'blocked', reason = 'on hold: dependency t0 was rejected' WHERE id = 't1'`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	tk, err := s.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Title != "old task" || tk.Status != TaskBlocked || tk.Reason != "on hold: dependency t0 was rejected" ||
		tk.HeldBy != "" || tk.ReturnStatus != "" {
		t.Fatalf("task after migration = %+v; want it kept, not held", tk)
	}
}
