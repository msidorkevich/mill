package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// wrdStore is a temporary store with g1's tasks a (pending) and b (depends on a; verified,
// approved and waiting for a to land).
func wrdStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Waiting", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "Waiting", Tasks: []taskspec.Spec{spec("a"), spec("b", "a")}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g1/b", store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/b", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordApprovalWaiting(ctx, "g1/b", 1, "publishes when g1/a lands; run mill sync g1 to land it"); err != nil {
		t.Fatal(err)
	}
	return s
}

// wrdModel renders the dashboard over s at width.
func wrdModel(t *testing.T, s Store, width int) *Model {
	t.Helper()
	m := New(dashOptions(t, s))
	m.Update(tea.WindowSizeMsg{Width: width, Height: 40})
	m.Update(tickMsg(clock))
	return m
}

func TestTasksPaneShowsWaitingReason(t *testing.T) {
	t.Parallel()
	m := wrdModel(t, wrdStore(t), 200)
	lines := dashLines(m)
	i := dashLineWith(lines, "$0.00", " b ")
	if i < 0 {
		t.Fatalf("no row for b:\n%s", screen(m))
	}
	if row := lines[i]; !strings.Contains(row, "verified · publishes when a lands") ||
		strings.Contains(row, "g1/a") || strings.Contains(row, "mill sync") {
		t.Errorf("row of b = %q, want verified · publishes when a lands", row)
	}
	j := dashLineWith(lines, "$0.00", " a ")
	if j < 0 {
		t.Fatalf("no row for a:\n%s", screen(m))
	}
	if strings.Contains(lines[j], "·") {
		t.Errorf("row of a, not waiting, has a note: %q", lines[j])
	}
}

// wrdFailingStore fails to read the waiting reasons.
type wrdFailingStore struct{ *store.Store }

func (wrdFailingStore) ApprovalWaitingReasons(context.Context, []string) (map[string]string, error) {
	return nil, errors.New("disk on fire")
}

func TestTasksPaneReportsWaitingReasonReadError(t *testing.T) {
	t.Parallel()
	m := wrdModel(t, wrdFailingStore{wrdStore(t)}, 200)
	if out := screen(m); !strings.Contains(out, "disk on fire") {
		t.Errorf("the read error is not shown:\n%s", out)
	}
}

func TestWaitingNoteCutsToWidth(t *testing.T) {
	t.Parallel()
	const reason = "publishes when g1/keeper-pr-comments-poll lands; run mill sync g1"
	if got, want := waitingNote("g1", reason, 100), "publishes when keeper-pr-comments-poll lands"; got != want {
		t.Errorf("waitingNote(100) = %q, want %q", got, want)
	}
	got := waitingNote("g1", reason, 20)
	if got != "publishes when keep…" || lipgloss.Width(got) != 20 {
		t.Errorf("waitingNote(20) = %q (width %d), want 20 columns ending in …", got, lipgloss.Width(got))
	}
	if got := waitingNote("g1", reason, 0); got != "" {
		t.Errorf("waitingNote(0) = %q, want empty", got)
	}
	// Other goals' ids, and longer goal ids sharing the prefix, keep their goal.
	if got, want := waitingNote("g1", "publishes when g2/x and g12/y land", 100), "publishes when g2/x and g12/y land"; got != want {
		t.Errorf("waitingNote other goals = %q, want %q", got, want)
	}
}
