package tui

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

const loadingWant = "the dashboard is still loading; try again in a moment"

// loadingEmptyStore opens a store without goals.
func loadingEmptyStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// loadingShown reports whether the screen shows the loading text for the action key.
func loadingShown(r *actRig, verb string) bool {
	return strings.Contains(screen(r.m), verb+": "+loadingWant)
}

func TestActionKeyWhileReadInFlightSaysDashboardIsLoading(t *testing.T) {
	t.Parallel()
	for key, verb := range map[string]string{"A": "approve plan", "R": "run", "k": "keep"} {
		t.Run(key, func(t *testing.T) {
			r := actModel(t, loadingEmptyStore(t))
			r.m.refresh(false) // a read is now in flight; its result is not applied
			if !r.m.reading {
				t.Fatal("no read is in flight")
			}
			drain(r.m, press(r.m, key))
			if !loadingShown(r, verb) {
				t.Errorf("screen lacks %q\n%s", verb+": "+loadingWant, screen(r.m))
			}
			if n := len(starts(r.f)); n != 0 {
				t.Errorf("%d processes started, want none", n)
			}
		})
	}
}

func TestActionKeyOnNeedsItemOfUnlistedGoalSaysDashboardIsLoading(t *testing.T) {
	t.Parallel()
	for key, verb := range map[string]string{"A": "approve plan", "R": "run"} {
		t.Run(key, func(t *testing.T) {
			r := actModel(t, loadingEmptyStore(t))
			kind := needs.KindApprovePlan
			if key == "R" {
				kind = needs.KindRunGoal
			}
			// The snapshot a torn read leaves: the item names a goal the Goals lack.
			r.m.snap.Needs = []needs.Item{{Kind: kind, GoalID: "g1", Title: "G", What: "x", Key: key}}
			r.m.needs.set(r.m.snap)
			press(r.m, "tab", "tab")
			if r.m.reading || r.m.pendingForce {
				t.Fatal("a read is pending; the test wants no read in flight")
			}
			drain(r.m, press(r.m, key))
			if got := actStatus(r.m); got != "✗ "+verb+": "+loadingWant {
				t.Errorf("status = %q, want the loading text", got)
			}
			if n := len(starts(r.f)); n != 0 {
				t.Errorf("%d processes started, want none", n)
			}
		})
	}
}

func TestActionKeyIsAllowedOnceTheReadListsTheGoal(t *testing.T) {
	t.Parallel()
	s := loadingEmptyStore(t)
	r := actModel(t, s)
	read := r.m.refresh(false)
	drain(r.m, press(r.m, "A"))
	if !loadingShown(r, "approve plan") {
		t.Fatalf("no loading text before the read\n%s", screen(r.m))
	}
	if _, err := s.CreateGoal(context.Background(), "Late", nil); err != nil {
		t.Fatal(err)
	}
	drain(r.m, read) // the read that lists g1 is applied
	if _, ok := r.m.goals.selected(); !ok {
		t.Fatal("g1 is not listed after the read")
	}
	drain(r.m, press(r.m, "A"))
	if got, want := starts(r.f), []string{"plan", "approve", "g1"}; len(got) != 1 || !slices.Equal(got[0], want) {
		t.Errorf("starts = %q, want [%q]", got, want)
	}
}
