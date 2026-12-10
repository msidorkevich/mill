package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/taskspec"
)

// gcLiveOwner is the claim owner gcOpen's liveness check reports alive; every other claim is
// dead.
const gcLiveOwner = "live-owner"

// gcOpen opens a temporary store whose clock reads *now and whose claim liveness check
// reports only gcLiveOwner's claims alive.
func gcOpen(t *testing.T, now *time.Time) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
		Now:        func() time.Time { return *now },
		ClaimAlive: func(c TaskClaim) (bool, error) { return c.Owner == gcLiveOwner, nil },
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// gcSeedTask creates goal-less task id with status, last changed at at.
func gcSeedTask(t *testing.T, s *Store, id, status string, at time.Time) {
	t.Helper()
	ctx := context.Background()
	if err := s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do it", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, `UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?`,
		status, at.UTC().Format(timeLayout), id); err != nil {
		t.Fatal(err)
	}
}

// gcClaim inserts a claim on task id held by owner.
func gcClaim(t *testing.T, s *Store, id, owner string) {
	t.Helper()
	if _, err := s.DB().Exec(`INSERT INTO task_claims (task_id, owner, pid, command, claimed_at) VALUES (?, ?, 4242, 'keep', ?)`,
		id, owner, fixed.Format(timeLayout)); err != nil {
		t.Fatal(err)
	}
}

func gcCount(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGCTasksMarksOnlySettledUnclaimedTasksBeforeCutoffRemovable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := gcOpen(t, &now)
	cutoff := fixed.Add(-24 * time.Hour)
	old, recent := cutoff.Add(-time.Hour), cutoff.Add(time.Hour)

	gcSeedTask(t, s, "landed-old", TaskLanded, old)
	gcSeedTask(t, s, "dropped-old", TaskDropped, old)
	gcSeedTask(t, s, "landed-recent", TaskLanded, recent)
	gcSeedTask(t, s, "published-old", TaskPublished, old)
	gcSeedTask(t, s, "blocked-old", TaskBlocked, old)
	gcSeedTask(t, s, "landed-claimed", TaskLanded, old)
	gcSeedTask(t, s, "landed-dead-claim", TaskLanded, old)
	gcClaim(t, s, "landed-claimed", gcLiveOwner)
	gcClaim(t, s, "landed-dead-claim", "dead-owner")

	got, err := s.GCTasks(ctx, cutoff)
	if err != nil {
		t.Fatalf("GCTasks: %v", err)
	}
	byID := map[string]GCTask{}
	for _, g := range got {
		byID[g.ID] = g
	}
	want := map[string]struct {
		removable, claimed bool
		reason             string
	}{
		"landed-old":        {true, false, ""},
		"dropped-old":       {true, false, ""},
		"landed-dead-claim": {true, false, ""},
		"landed-recent":     {false, false, "not before the cutoff"},
		"published-old":     {false, false, "published"},
		"blocked-old":       {false, false, "blocked"},
		"landed-claimed":    {false, true, "claimed by mill keep (pid 4242)"},
	}
	if len(got) != len(want) {
		t.Fatalf("GCTasks returned %d tasks, want %d: %+v", len(got), len(want), got)
	}
	for id, w := range want {
		g, ok := byID[id]
		if !ok {
			t.Errorf("%s missing from GCTasks", id)
			continue
		}
		if g.Removable != w.removable || g.Claimed != w.claimed {
			t.Errorf("%s: Removable=%v Claimed=%v, want %v %v (%+v)", id, g.Removable, g.Claimed, w.removable, w.claimed, g)
		}
		if w.reason == "" && g.Reason != "" || !strings.Contains(g.Reason, w.reason) {
			t.Errorf("%s: Reason = %q, want it to contain %q", id, g.Reason, w.reason)
		}
		if g.GoalID != "" {
			t.Errorf("%s: GoalID = %q, want '' for a goal-less task", id, g.GoalID)
		}
	}
	if !byID["landed-old"].SettledAt.Equal(old) || !byID["landed-recent"].SettledAt.Equal(recent) {
		t.Errorf("SettledAt = %v, %v; want %v, %v", byID["landed-old"].SettledAt, byID["landed-recent"].SettledAt, old, recent)
	}
	if !byID["published-old"].SettledAt.IsZero() {
		t.Errorf("published task SettledAt = %v, want zero", byID["published-old"].SettledAt)
	}
}

func TestGCTasksReportsGoalOfGoalTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := gcOpen(t, &now)
	g := addTaskGoal(t, s, GoalRunning)
	got, err := s.GCTasks(ctx, fixed)
	if err != nil {
		t.Fatalf("GCTasks: %v", err)
	}
	if len(got) != 2 || got[0].GoalID != g || got[1].GoalID != g || got[0].Removable {
		t.Fatalf("GCTasks = %+v; want two pending tasks of goal %s, not removable", got, g)
	}
}

func TestGCGoalsListsStatusTimesAndDeletedGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := gcOpen(t, &now)
	landed := addTaskGoal(t, s, GoalApproved)
	now = fixed.Add(time.Hour)
	if err := s.SetGoalStatus(ctx, landed, GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	draft, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	now = fixed.Add(2 * time.Hour)
	if err := s.DeleteDraftGoal(ctx, draft.ID); err != nil {
		t.Fatal(err)
	}

	got, err := s.GCGoals(ctx)
	if err != nil {
		t.Fatalf("GCGoals: %v", err)
	}
	want := map[string]GCGoal{
		landed:   {ID: landed, Status: GoalLanded, Since: fixed.Add(time.Hour), CreatedAt: fixed},
		draft.ID: {ID: draft.ID, Status: GoalDeleted, Since: fixed.Add(2 * time.Hour)},
	}
	if len(got) != len(want) {
		t.Fatalf("GCGoals = %+v, want %d goals", got, len(want))
	}
	for _, g := range got {
		w := want[g.ID]
		if g.Status != w.Status || !g.Since.Equal(w.Since) || !g.CreatedAt.Equal(w.CreatedAt) {
			t.Errorf("goal %s = %+v, want %+v", g.ID, g, w)
		}
	}
}

// gcSeedGates records passed gates: tree "old" at fixed-48h, "edge" at the cutoff itself
// and "new" at fixed, returning the cutoff (fixed-24h) and the old row's result.
func gcSeedGates(t *testing.T, s *Store, now *time.Time) (cutoff time.Time, oldResult string) {
	t.Helper()
	ctx := context.Background()
	cutoff = fixed.Add(-24 * time.Hour)
	oldResult = `{"passed":true,"note":"é"}` // é is two bytes: bytes count bytes, not characters
	for _, g := range []struct {
		tree   string
		at     time.Time
		result string
	}{
		{"old", fixed.Add(-48 * time.Hour), oldResult},
		{"edge", cutoff, `{"passed":true}`},
		{"new", fixed, `{"passed":true}`},
	} {
		*now = g.at
		if err := s.RecordGatePass(ctx, g.tree, "fp", "t", []byte(g.result)); err != nil {
			t.Fatal(err)
		}
	}
	*now = fixed
	return cutoff, oldResult
}

func TestGateResultsBeforeCountsWithoutDeleting(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := gcOpen(t, &now)
	cutoff, oldResult := gcSeedGates(t, s, &now)

	rows, bytes, err := s.GateResultsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("GateResultsBefore: %v", err)
	}
	if rows != 1 || bytes != int64(len(oldResult)) {
		t.Fatalf("GateResultsBefore = %d rows, %d bytes; want 1, %d", rows, bytes, len(oldResult))
	}
	if n := gcCount(t, s, "gate_results"); n != 3 {
		t.Fatalf("gate_results has %d rows after GateResultsBefore, want 3", n)
	}
	if _, ok, err := s.PassedGate(ctx, "old", "fp"); err != nil || !ok {
		t.Fatalf("PassedGate(old) = %v, %v after a count; want a hit", ok, err)
	}
}

func TestDeleteGateResultsBeforeDeletesOnlyOlderRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := gcOpen(t, &now)
	cutoff, oldResult := gcSeedGates(t, s, &now)
	if _, err := s.AppendEvent(ctx, "init", "", "", nil); err != nil {
		t.Fatal(err)
	}
	events := gcCount(t, s, "events")

	wantRows, wantBytes, err := s.GateResultsBefore(ctx, cutoff)
	if err != nil {
		t.Fatal(err)
	}
	rows, bytes, err := s.DeleteGateResultsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("DeleteGateResultsBefore: %v", err)
	}
	if rows != 1 || bytes != int64(len(oldResult)) || rows != wantRows || bytes != wantBytes {
		t.Fatalf("DeleteGateResultsBefore = %d rows, %d bytes; want 1, %d (as GateResultsBefore: %d, %d)",
			rows, bytes, len(oldResult), wantRows, wantBytes)
	}
	if _, ok, err := s.PassedGate(ctx, "old", "fp"); err != nil || ok {
		t.Fatalf("PassedGate(old) = %v, %v after delete; want a miss so the gate runs again", ok, err)
	}
	for _, tree := range []string{"edge", "new"} {
		if _, ok, err := s.PassedGate(ctx, tree, "fp"); err != nil || !ok {
			t.Fatalf("PassedGate(%s) = %v, %v after delete; want a hit", tree, ok, err)
		}
	}
	if n := gcCount(t, s, "events"); n != events {
		t.Fatalf("events = %d after delete, want %d", n, events)
	}
	if rows, bytes, err := s.DeleteGateResultsBefore(ctx, cutoff); err != nil || rows != 0 || bytes != 0 {
		t.Fatalf("second DeleteGateResultsBefore = %d, %d, %v; want 0, 0, nil", rows, bytes, err)
	}
}
