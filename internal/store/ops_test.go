package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
)

// A goal created before ops_recorded counts no operator-action events, so it has no source
// for grants either: grant is one of the legacyKinds the opsstats tests expect as null.
func init() {
	legacyKinds = append(legacyKinds, OpGrant)
}

func operatorActionEvents(t *testing.T, s *Store) []Event {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []Event
	for _, e := range evs {
		if e.Kind == "operator-action" {
			out = append(out, e)
		}
	}
	return out
}

func TestRecordOperatorActionWritesOneGoalEvent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	task := TaskID(g.ID, "a")
	if err := s.RecordOperatorAction(ctx, g.ID, OpRetry, OpOriginDashboard, task, "blocked tasks"); err != nil {
		t.Fatalf("RecordOperatorAction: %v", err)
	}
	evs := operatorActionEvents(t, s)
	if len(evs) != 1 {
		t.Fatalf("operator-action events = %d, want 1: %+v", len(evs), evs)
	}
	e := evs[0]
	if e.GoalID != g.ID || e.TaskID != task {
		t.Fatalf("event goal_id, task_id = %q, %q; want %q, %q", e.GoalID, e.TaskID, g.ID, task)
	}
	var d map[string]any
	if err := json.Unmarshal(e.Data, &d); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"action": "retry", "origin": "dashboard", "task": task, "detail": "blocked tasks"}
	if len(d) != len(want) {
		t.Fatalf("data = %v, want %v", d, want)
	}
	for k, v := range want {
		if d[k] != v {
			t.Fatalf("data = %v, want %v", d, want)
		}
	}

	// A goal-level action has no task: task_id is empty and task/detail are omitted.
	if err := s.RecordOperatorAction(ctx, g.ID, OpSync, OpOriginCLI, "", ""); err != nil {
		t.Fatalf("RecordOperatorAction without task: %v", err)
	}
	evs = operatorActionEvents(t, s)
	if len(evs) != 2 {
		t.Fatalf("operator-action events = %d, want 2", len(evs))
	}
	if e := evs[1]; e.GoalID != g.ID || e.TaskID != "" || string(e.Data) != `{"action":"sync","origin":"cli"}` {
		t.Fatalf("goal-level event = %+v (data %s)", e, e.Data)
	}
}

func TestRecordOperatorActionRejectsUnknownActionAndAutoOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, goal, action, origin, want string
	}{
		{"unknown action", g.ID, "explode", OpOriginCLI, `unknown action "explode"`},
		{"unknown origin", g.ID, OpSync, "cron", `unknown origin "cron"`},
		{"empty origin", g.ID, OpSync, "", `unknown origin ""`},
		{"auto origin of a sync", g.ID, OpSync, OpOriginAuto, `origin "auto"`},
		{"auto origin of a drop", g.ID, OpDrop, OpOriginAuto, `origin "auto"`},
		{"auto origin of a send back", g.ID, OpSendBack, OpOriginAuto, `origin "auto"`},
		{"empty goal", "", OpSync, OpOriginCLI, "goal id is empty"},
	}
	for _, c := range cases {
		err := s.RecordOperatorAction(ctx, c.goal, c.action, c.origin, "", "")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want one containing %q", c.name, err, c.want)
		}
	}
	if evs := operatorActionEvents(t, s); len(evs) != 0 {
		t.Fatalf("rejected actions wrote events: %+v", evs)
	}
}

func TestMigrationMarksExistingGoalsOpsNotRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	if !migrations[opsRecordedVersion-1].Additive {
		t.Fatalf("migration %d (ops_recorded) must be additive", opsRecordedVersion)
	}
	old, err := openWith(ctx, path, migrations[:opsRecordedVersion-1])
	if err != nil {
		t.Fatal(err)
	}
	// A goal row as a mill of that schema wrote it (today's CreateGoal needs later tables).
	g := Goal{ID: "g1"}
	if _, err := old.DB().ExecContext(ctx, `INSERT INTO goals (id, title, status, created_at, updated_at)
		VALUES ('g1', 'before', 'draft', '2026-11-21T12:00:00.000000000Z', '2026-11-21T12:00:00.000000000Z')`); err != nil {
		t.Fatal(err)
	}
	_, oldMinReader := readMinReader(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if _, minReader := readMinReader(t, s); minReader != blockStateMinReaderAfter(oldMinReader) {
		t.Fatalf("min_reader = %d, want %d (unchanged)", minReader, blockStateMinReaderAfter(oldMinReader))
	}
	if got, err := s.GoalOpsRecorded(ctx, g.ID); err != nil || got {
		t.Fatalf("GoalOpsRecorded(%s) of a goal from before the migration = %v, %v; want false", g.ID, got, err)
	}
	n, err := s.CreateGoal(ctx, "after", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.GoalOpsRecorded(ctx, n.ID); err != nil || !got {
		t.Fatalf("GoalOpsRecorded(%s) of a new goal = %v, %v; want true", n.ID, got, err)
	}
	if _, err := s.GoalOpsRecorded(ctx, "g99"); err == nil {
		t.Fatal("GoalOpsRecorded of a missing goal: want an error")
	}
}

func TestRecordOperatorActionAcceptsForgeOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOperatorAction(ctx, g.ID, OpSendBack, OpOriginForge, TaskID(g.ID, "a"), ""); err != nil {
		t.Fatalf("RecordOperatorAction with origin forge: %v", err)
	}
	evs := operatorActionEvents(t, s)
	if len(evs) != 1 || !strings.Contains(string(evs[0].Data), `"origin":"forge"`) {
		t.Fatalf("operator-action events = %+v, want one with origin forge", evs)
	}
}

func TestRecordOperatorActionAcceptsAutoOriginForRetryOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOperatorAction(ctx, g.ID, OpRetry, OpOriginAuto, TaskID(g.ID, "a"), "flaky fix landed: g2"); err != nil {
		t.Fatalf("RecordOperatorAction retry with origin auto: %v", err)
	}
	for _, action := range OpKinds {
		if action == OpRetry {
			continue
		}
		if err := s.RecordOperatorAction(ctx, g.ID, action, OpOriginAuto, "", ""); err == nil || !strings.Contains(err.Error(), `origin "auto"`) {
			t.Errorf("%s with origin auto: err = %v, want a refusal", action, err)
		}
	}
	evs := operatorActionEvents(t, s)
	if len(evs) != 1 || string(evs[0].Data) != `{"action":"retry","origin":"auto","task":"`+TaskID(g.ID, "a")+`","detail":"flaky fix landed: g2"}` {
		t.Fatalf("operator-action events = %+v, want the one auto retry", evs)
	}
}
