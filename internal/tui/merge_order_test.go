package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/waves"
)

// movStore has g1 with a stacked pair (a <- b, both published) and g2 with nothing published.
func movStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, specs := range [][]taskspec.Spec{{spec("a"), spec("b", "a")}, {spec("c")}} {
		g, err := s.CreateGoal(ctx, "goal", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Tasks: specs}); err != nil {
			t.Fatal(err)
		}
	}
	movPublish(t, s, "g1/a", "main", "https://example.test/pr/1")
	movPublish(t, s, "g1/b", "review/g1/a", "https://example.test/pr/2")
	return s
}

func movPublish(t *testing.T, s *store.Store, id, onto, pr string) {
	t.Helper()
	ctx := context.Background()
	storetest.SetStatus(t, s, id, store.TaskPublished)
	if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", PublishedRef: "review/" + id, PublishedSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	g, _ := store.SplitTaskID(id)
	if err := s.RecordTaskPublished(ctx, g, id, store.TaskPublishedData{Ref: "review/" + id, Onto: onto}); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordHookRun(ctx, g, id, store.HookRunData{Event: "publish", OutputTail: "opened pull request " + pr + ".\n"}); err != nil {
		t.Fatal(err)
	}
}

func movModel(t *testing.T, s *store.Store, items []needs.Item) *Model {
	t.Helper()
	m := New(Options{
		Store:   s,
		Paths:   project.PathsAt(t.TempDir()),
		Runner:  NewFakeRunner(),
		Now:     func() time.Time { return clock },
		Getenv:  func(string) string { return "" },
		TempDir: t.TempDir(),
		Needs:   func(context.Context) ([]needs.Item, error) { return items, nil },
		Waves: func(ctx context.Context, goal string) (waves.Doc, error) {
			return waves.Compute(ctx, s, "main", goal)
		},
	})
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 50})
	asyncTick(m, clock)
	return m
}

func movSelectGoal(t *testing.T, m *Model, id string) {
	t.Helper()
	for range len(m.snap.Goals) {
		if g, _ := m.goals.selected(); g.ID == id {
			return
		}
		press(m, "down")
	}
	t.Fatalf("goal %s not in the Goals pane", id)
}

func TestMergeOrderViewListsRoundsOfStackedGoal(t *testing.T) {
	t.Parallel()
	items := []needs.Item{{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/b", What: "waits for #1 (g1/a)", Round: 2, CI: "passing",
		WaitsFor: []string{"g1/a"}}}
	m := movModel(t, movStore(t), items)
	movSelectGoal(t, m, "g1")
	press(m, "w")
	v := screen(m)
	order := []string{
		"Round 1 (merge now, any order)",
		"g1/a  https://example.test/pr/1  into main",
		"Round 2 (after round 1)",
		"g1/b  https://example.test/pr/2  into review/g1/a  waits for #1 (g1/a)  CI passing",
	}
	last := -1
	for _, want := range order {
		i := strings.Index(v, want)
		if i < 0 || i < last {
			t.Fatalf("view lacks %q in order:\n%s", want, v)
		}
		last = i
	}
	press(m, "esc")
	if v := screen(m); strings.Contains(v, "Round 1") || !strings.Contains(v, "Goals") {
		t.Errorf("esc did not return to the panes:\n%s", v)
	}
}

func TestMergeOrderViewOfEmptyGoalSaysNothingToMerge(t *testing.T) {
	t.Parallel()
	m := movModel(t, movStore(t), nil)
	movSelectGoal(t, m, "g2")
	press(m, "w")
	if v := screen(m); !strings.Contains(v, "nothing to merge") || strings.Contains(v, "Round 1") {
		t.Errorf("empty goal view:\n%s", v)
	}
}

func TestMergeOrderViewOpensFromNeedsPaneAndShowsRoundThere(t *testing.T) {
	t.Parallel()
	items := []needs.Item{{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/b", What: "waits for #1 (g1/a)", Round: 2, WaitsFor: []string{"g1/a"}}}
	m := movModel(t, movStore(t), items)
	if v := screen(m); !strings.Contains(v, "(round 2)") {
		t.Errorf("the Needs you pane lacks the round:\n%s", v)
	}
	press(m, "tab", "tab", "w")
	if v := screen(m); !strings.Contains(v, "Round 2 (after round 1)") {
		t.Errorf("w from Needs you did not open the goal's merge order:\n%s", v)
	}
}

func TestMergeOrderShowsWaitsFor(t *testing.T) {
	t.Parallel()
	s := movStore(t)
	// PR #1 is green, ready and mergeable at its published head; #2 waits for it to land.
	if _, err := s.AppendEvent(context.Background(), cistatus.Event, "g1", "g1/a",
		map[string]any{"sha": "abc", "state": "success", "draft": false, "mergeable": "mergeable"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCIStatus(context.Background(), "g1/a", "abc", "success"); err != nil {
		t.Fatal(err)
	}
	items, err := needs.Compute(context.Background(), s, needs.Options{Base: "main", AutoPublish: true})
	if err != nil {
		t.Fatalf("needs.Compute: %v", err)
	}
	m := movModel(t, s, items)
	// PR #1 is safe and listed; PR #2 waits (parent unlanded), so it is only on its row.
	v := screen(m)
	if !strings.Contains(v, "g1/a #1 (round 1) ci-green — review and merge") {
		t.Errorf("Needs you lacks the mergeable PR #1:\n%s", v)
	}
	if strings.Contains(v, "(round 2)") {
		t.Errorf("Needs you lists the waiting PR #2:\n%s", v)
	}
	movSelectGoal(t, m, "g1")
	if v := screen(m); !strings.Contains(v, "waiting: parent a (#1) to land") {
		t.Errorf("the Tasks pane row lacks the waiting text of PR #2:\n%s", v)
	}
	press(m, "w")
	v = screen(m)
	if !strings.Contains(v, "g1/b  https://example.test/pr/2  into review/g1/a  waiting: parent g1/a (#1) to land") {
		t.Errorf("merge order does not show what the stacked PR waits for:\n%s", v)
	}
	if strings.Contains(v, "into main  waits for") {
		t.Errorf("merge order shows the PR onto main as waiting:\n%s", v)
	}

	// Without a Needs-you item the view still names the parents.
	m = movModel(t, s, nil)
	movSelectGoal(t, m, "g1")
	press(m, "w")
	if v := screen(m); !strings.Contains(v, "into review/g1/a  waits for g1/a") {
		t.Errorf("merge order without Needs-you items lacks the waited-for parent:\n%s", v)
	}
}

func TestMergeOrderKeyIsInHelp(t *testing.T) {
	t.Parallel()
	m := movModel(t, movStore(t), nil)
	press(m, "?")
	if v := screen(m); !strings.Contains(v, "merge order") {
		t.Errorf("help lacks the w key:\n%s", v)
	}
}
