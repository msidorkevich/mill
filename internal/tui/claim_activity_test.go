package tui

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tcaStore is a temporary store with g1's tasks a (verified) and b (published). Its clock
// reads *now, and every claim's process counts as alive except those of the command "dead".
func tcaStore(t *testing.T, now *time.Time) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return *now },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return c.Command != "dead", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Claims", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "Claims", Tasks: []taskspec.Spec{spec("a"), spec("b")}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	storetest.SetStatus(t, s, "g1/b", store.TaskPublished)
	return s
}

// tcaClaim claims task id for command and, unless activity is empty, sets it.
func tcaClaim(t *testing.T, s *store.Store, command, id, activity string) store.Claimer {
	t.Helper()
	ctx := context.Background()
	c := store.NewClaimer(command)
	if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
		t.Fatal(err)
	}
	if activity != "" {
		if err := s.SetClaimActivity(ctx, c, id, activity); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// tcaRow renders the dashboard over s at now and returns the Tasks pane's line of label.
func tcaRow(t *testing.T, s *store.Store, now time.Time, label string) string {
	t.Helper()
	opts := dashOptions(t, s)
	opts.Now = func() time.Time { return now }
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	m.Update(tickMsg(now))
	lines := dashLines(m)
	i := dashLineWith(lines, "$0.00", " "+label+" ")
	if i < 0 {
		t.Fatalf("no row for %s:\n%s", label, screen(m))
	}
	return lines[i]
}

func TestTasksPaneShowsClaimActivityOfVerifiedAndPublishedTasks(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	tcaClaim(t, s, "sync", "g1/a", "")
	tcaClaim(t, s, "keep", "g1/b", "")
	// The activities start a minute after the claims: durations count from the activity.
	now = clock.Add(time.Minute)
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for id, activity := range map[string]string{"g1/a": "sync: restack", "g1/b": "waiting for load"} {
		c := claims[id]
		if err := s.SetClaimActivity(context.Background(), store.Claimer{Owner: c.Owner}, id, activity); err != nil {
			t.Fatal(err)
		}
	}
	at := now.Add(3 * time.Minute)
	for label, want := range map[string]string{"a": "▸ sync: restack 3m00s", "b": "▸ waiting for load 3m00s"} {
		if row := tcaRow(t, s, at, label); !strings.Contains(row, want) {
			t.Errorf("row of %s = %q, want %q", label, row, want)
		}
	}
}

func TestTasksPaneShowsCommandOfClaimWithoutActivity(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	tcaClaim(t, s, "keep", "g1/b", "")
	if row := tcaRow(t, s, clock.Add(2*time.Minute), "b"); !strings.Contains(row, "▸ keep 2m00s") {
		t.Errorf("row = %q, want the claiming command and the time since the claim", row)
	}
}

func TestTasksPanePrefersRunningAttemptOverClaim(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	tcaClaim(t, s, "sync", "g1/a", "sync: restack")
	if _, err := s.StartAttempt(context.Background(), "g1/a", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	row := tcaRow(t, s, clock.Add(time.Minute), "a")
	if !strings.Contains(row, "▸ implementer 1m00s") || strings.Contains(row, "sync: restack") {
		t.Errorf("row = %q, want the attempt's role only", row)
	}
}

func TestTasksPaneLeavesClaimsUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := clock
	s := tcaStore(t, &now)
	tcaClaim(t, s, "sync", "g1/a", "sync: gate")
	dead := tcaClaim(t, s, "dead", "g1/b", "keep: waiting for gate")
	before, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if row := tcaRow(t, s, clock, "b"); strings.Contains(row, "▸") {
		t.Errorf("row = %q, want no activity for a dead process's claim", row)
	}
	after, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("claims changed:\nbefore %+v\nafter  %+v", before, after)
	}
	// Setting an activity succeeds only while the claim's row exists.
	if err := s.SetClaimActivity(ctx, dead, "g1/b", "still held"); err != nil {
		t.Errorf("the dashboard removed the dead process's claim: %v", err)
	}
}
