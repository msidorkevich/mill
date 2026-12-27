package store

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"
)

func countRunDied(t *testing.T, s *Store, goalID string) int {
	t.Helper()
	evs, err := s.queryEvents(context.Background(), `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE kind = 'run-died' AND goal_id = ? ORDER BY seq`, goalID)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

func TestEventKindRunDiedIsDeclaredWithItsDataFields(t *testing.T) {
	t.Parallel()
	k, ok := LookupEventKind("run-died")
	if !ok || k.Scope != "goal" || k.Status {
		t.Fatalf("LookupEventKind(run-died) = %+v, %v; want scope goal, no status", k, ok)
	}
	typ := reflect.TypeOf(k.Data)
	var tags []string
	for i := range typ.NumField() {
		tags = append(tags, typ.Field(i).Tag.Get("json"))
	}
	want := []string{"run_id", "pid", "goals", "stopped_at", "log", "log_tail"}
	if !slices.Equal(tags, want) {
		t.Fatalf("run-died data fields = %v; want %v", tags, want)
	}
}

func TestRecordRunDiedWritesOncePerGoalAndRunID(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	s := hookStores(t, hookRoot, 1, live)[0]
	g1, err := s.CreateGoal(ctx, "one", nil)
	if err != nil {
		t.Fatal(err)
	}
	g2, err := s.CreateGoal(ctx, "two", nil)
	if err != nil {
		t.Fatal(err)
	}
	d := RunDiedData{RunID: "r1", PID: 42, Goals: []string{g1.ID}, StoppedAt: "2026-01-01T00:00:00Z", Log: "/l", LogTail: []string{"x"}}
	for i, c := range []struct {
		goal  string
		runID string
		want  bool
	}{
		{g1.ID, "r1", true},
		{g1.ID, "r1", false},
		{g2.ID, "r1", true},
		{g1.ID, "r2", true},
	} {
		d.RunID = c.runID
		got, err := s.RecordRunDied(ctx, c.goal, d)
		if err != nil || got != c.want {
			t.Fatalf("call %d = %v, %v; want %v", i, got, err, c.want)
		}
	}
	if n := countRunDied(t, s, g1.ID); n != 2 {
		t.Fatalf("goal one has %d run-died events; want 2 (r1, r2)", n)
	}
	if n := countRunDied(t, s, g2.ID); n != 1 {
		t.Fatalf("goal two has %d run-died events; want 1", n)
	}
}

func TestEventHookClaimReturnsRunDiedEventsOfItsRepositoryInSeqOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	path := t.TempDir() + "/mill.db"
	openRepo := func(root string) *Store {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Repo: Repo{Root: root}, ClaimAlive: live.alive})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s, other := openRepo(hookRoot), openRepo("/work/beta")
	g, err := s.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	og, err := other.CreateGoal(ctx, "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := hookClaimer(t, live)
	if _, _, err := s.ClaimEventHookRange(ctx, hookRoot, h); err != nil {
		t.Fatal(err)
	}

	first := appendStatus(t, s, g.ID)
	if ok, err := other.RecordRunDied(ctx, og.ID, RunDiedData{RunID: "x"}); err != nil || !ok {
		t.Fatalf("other repository run-died = %v, %v", ok, err)
	}
	if ok, err := s.RecordRunDied(ctx, g.ID, RunDiedData{RunID: "r1"}); err != nil || !ok {
		t.Fatalf("run-died = %v, %v", ok, err)
	}
	third := appendStatus(t, s, g.ID)

	c, ok, err := s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil || !ok {
		t.Fatalf("claim = %+v, %v, %v", c, ok, err)
	}
	var kinds []string
	for _, e := range c.Events {
		kinds = append(kinds, e.Kind)
	}
	if !slices.Equal(kinds, []string{"task-status", "run-died", "task-status"}) ||
		c.Events[0].Seq != first || c.Events[2].Seq != third || c.Events[0].Seq >= c.Events[1].Seq || c.Events[1].Seq >= c.Events[2].Seq {
		t.Fatalf("claimed events %v (seqs %v); want task-status, run-died, task-status of this repository in seq order", kinds, seqs(c.Events))
	}
}
