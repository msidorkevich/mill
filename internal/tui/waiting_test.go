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

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/waits"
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
	if _, err := s.RecordApprovalWait(ctx, "g1/b", 1, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/a"}}); err != nil {
		t.Fatal(err)
	}
	return s
}

// wrdOptions are dashOptions over s with the waits derived from it.
func wrdOptions(t *testing.T, s *store.Store) Options {
	t.Helper()
	opts := dashOptions(t, s)
	opts.Waits = func(ctx context.Context) (map[string]waits.TaskWait, error) {
		ws, err := waits.All(ctx, s, waits.Options{})
		byID := map[string]waits.TaskWait{}
		for _, w := range ws {
			byID[w.TaskID] = w
		}
		return byID, err
	}
	return opts
}

// wrdModel renders the dashboard of opts at width.
func wrdModel(t *testing.T, opts Options, width int) *Model {
	t.Helper()
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: width, Height: 40})
	asyncTick(m, clock)
	return m
}

func TestTasksPaneAndDetailShowWaitOfApprovedTask(t *testing.T) {
	t.Parallel()
	m := wrdModel(t, wrdOptions(t, wrdStore(t)), 200)
	const want = "publishes when a lands"
	if row := tslRow(t, m, "b"); !strings.Contains(row, "verified · "+want) || strings.Contains(row, "g1/a") {
		t.Errorf("row of b = %q, want verified · %s", row, want)
	}
	if row := tslRow(t, m, "a"); strings.Contains(row, "·") {
		t.Errorf("row of a, not waiting, has a note: %q", row)
	}
	text := store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/a"}}.Text()
	if out := tslDetail(t, m, "g1/b", 200); strings.Count(out, "waiting: ") != 1 || !strings.Contains(out, "waiting: "+text) {
		t.Errorf("detail of b, want waiting: %s:\n%s", text, out)
	}
}

func TestTasksPaneAndDetailShowDeadWait(t *testing.T) {
	t.Parallel()
	s := wrdStore(t)
	// a waits for b to finish, but b is not running.
	if err := s.SetWait(context.Background(), "g1/a", store.Wait{Kind: store.WaitTask, Tasks: []string{"g1/b"}}); err != nil {
		t.Fatal(err)
	}
	opts := wrdOptions(t, s)
	// The merge item of the task's PR does not hide that the wait is dead.
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		return []needs.Item{{Kind: needs.KindMerge, Info: true, GoalID: "g1", TaskID: "g1/a", What: "waiting: CI running"}}, nil
	}
	m := wrdModel(t, opts, 200)
	if row := tslRow(t, m, "a"); !strings.Contains(row, "· waits for b to finish, but it is no longer running") {
		t.Errorf("row of a = %q, want the dead wait", row)
	}
	if out := tslDetail(t, m, "g1/a", 200); !strings.Contains(out, "waiting: waits for g1/b to finish, but it is no longer running") {
		t.Errorf("detail of a lacks the dead wait:\n%s", out)
	}
}

func TestTasksPaneReportsWaitingReasonReadError(t *testing.T) {
	t.Parallel()
	opts := dashOptions(t, wrdStore(t))
	opts.Waits = func(context.Context) (map[string]waits.TaskWait, error) {
		return nil, errors.New("disk on fire")
	}
	m := wrdModel(t, opts, 200)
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

// trpModel renders the dashboard of wrdStore with task a in status, with a recorded combined
// check wait when wait is set and a waiting merge item when merge is set.
func trpModel(t *testing.T, status string, wait, merge bool) *Model {
	t.Helper()
	s := wrdStore(t)
	storetest.SetStatus(t, s, "g1/a", store.TaskPublished)
	if status != store.TaskPublished {
		storetest.SetStatus(t, s, "g1/a", status)
	}
	if wait {
		g, err := s.CreateGoal(context.Background(), "Other", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(context.Background(), g.ID, plan.Plan{Goal: "Other", Tasks: []taskspec.Spec{spec("x")}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, "g2/x", store.TaskPublished)
		// Both heads are gated, so a combined check can take them: the wait is not dead.
		for _, id := range []string{"g1/a", "g2/x"} {
			if err := s.SaveBranch(context.Background(), store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", HeadSHA: "abc", GateSHA: "abc"}); err != nil {
				t.Fatal(err)
			}
		}
		w := store.Wait{Kind: store.WaitCombined, Tasks: []string{"g2/x"}, Detail: "internal/cli", Head: "abc", Base: "def"}
		if err := s.SetWait(context.Background(), "g1/a", w); err != nil {
			t.Fatal(err)
		}
	}
	opts := wrdOptions(t, s)
	if merge {
		opts.Needs = func(context.Context) ([]needs.Item, error) {
			return []needs.Item{{Kind: needs.KindMerge, Info: true, GoalID: "g1", TaskID: "g1/a", What: "waiting: CI running"}}, nil
		}
	}
	m := wrdModel(t, opts, 200)
	if wait {
		movSelectGoal(t, m, "g1")
	}
	return m
}

const trpCombined = "waits for a combined check with g2/x (both change internal/cli)"

func TestTasksPaneAndDetailShowCombinedCheckWaitOfCIGreenTask(t *testing.T) {
	t.Parallel()
	for _, merge := range []bool{false, true} {
		m := trpModel(t, store.TaskCIGreen, true, merge)
		if row := tslRow(t, m, "a"); !strings.Contains(row, "ci-green · "+trpCombined) || strings.Contains(row, "CI running") {
			t.Errorf("merge item %v: row of a = %q, want the combined check wait", merge, row)
		}
		if out := tslDetail(t, m, "g1/a", 200); !strings.Contains(out, "waiting: "+trpCombined) {
			t.Errorf("merge item %v: detail of a lacks the combined check wait:\n%s", merge, out)
		}
	}
}

func TestTasksPaneShowsMergeItemOfCIGreenTaskWithoutWait(t *testing.T) {
	t.Parallel()
	m := trpModel(t, store.TaskCIGreen, false, true)
	if row := tslRow(t, m, "a"); !strings.Contains(row, "ci-green · waiting: CI running") {
		t.Errorf("row of a = %q, want the merge item's text", row)
	}
}

func TestTasksPaneAndDetailShowNoWaitOfMergeableTask(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ wait, merge bool }{{true, false}, {false, true}, {true, true}} {
		m := trpModel(t, store.TaskMergeable, c.wait, c.merge)
		if row := tslRow(t, m, "a"); !strings.Contains(row, "mergeable") || strings.Contains(row, "·") {
			t.Errorf("%+v: row of a = %q, want mergeable without a wait", c, row)
		}
		if out := tslDetail(t, m, "g1/a", 200); strings.Contains(out, "waiting: ") {
			t.Errorf("%+v: detail of a shows a wait:\n%s", c, out)
		}
	}
}
