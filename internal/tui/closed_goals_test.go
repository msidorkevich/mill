package tui

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// closedGoalsSetup seeds an active, a landed and a dropped goal and returns the model of a
// dashboard over them with showClosed as its Options.ShowClosed, after its first read.
func closedGoalsSetup(t *testing.T, showClosed bool) (*Model, []string) {
	t.Helper()
	ctx := context.Background()
	now := clock
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time {
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ids := bulkReadSeed(t, st, 1, 1, 1)
	if err := st.SetGoalStatus(ctx, ids[1], store.GoalLanded, "landed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetGoalStatus(ctx, ids[2], store.GoalDropped, "dropped"); err != nil {
		t.Fatal(err)
	}
	m := New(Options{Store: st, Now: func() time.Time { return clock }, ShowClosed: showClosed})
	asyncTick(m, clock)
	return m, ids
}

// listedGoals returns the ids of the goals in the dashboard snapshot, as a set.
func listedGoals(m *Model) map[string]bool {
	out := map[string]bool{}
	for _, g := range m.snap.Goals {
		out[g.ID] = true
	}
	return out
}

func TestDashboardHidesClosedGoalsByDefault(t *testing.T) {
	m, ids := closedGoalsSetup(t, false)
	got := listedGoals(m)
	if len(got) != 1 || !got[ids[0]] {
		t.Fatalf("the dashboard lists %v, want only the active goal %s", got, ids[0])
	}
}

func TestDashboardShowsClosedGoalsWithShowClosed(t *testing.T) {
	m, ids := closedGoalsSetup(t, true)
	got := listedGoals(m)
	if len(got) != 3 {
		t.Fatalf("the dashboard lists %v, want all three goals", got)
	}
	for _, id := range ids {
		if !got[id] {
			t.Errorf("the dashboard does not list goal %s", id)
		}
	}
}
