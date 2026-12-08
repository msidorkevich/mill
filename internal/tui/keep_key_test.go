package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

// tkkNeeds is a model over the two-repository fixture with the Needs you pane focused on its
// only item.
func tkkNeeds(t *testing.T, fx *tuiReposFix, item needs.Item) *tuiReposRig {
	t.Helper()
	r := tuiReposModel(t, fx, []needs.Item{item})
	press(r.m, "tab", "tab")
	return r
}

// tkkCheckToggle presses k twice and checks that the first press starts the goal's watch in
// dir and the second interrupts it.
func tkkCheckToggle(t *testing.T, r *tuiReposRig, goal, dir string) {
	t.Helper()
	r.f.Script(FakeResult{Running: true}, "keep", goal, "--watch")
	press(r.m, "k")
	c := tuiReposLastStart(t, r.f)
	if want := []string{"keep", goal, "--watch"}; !slices.Equal(c.Args, want) || c.Dir != dir {
		t.Fatalf("k ran %q in %q, want %q in %q", c.Args, c.Dir, want, dir)
	}
	press(r.m, "k")
	if n := len(r.f.Calls()); n != 1 {
		t.Errorf("second k started another command: %+v", r.f.Calls())
	}
	if n := r.f.Procs()[0].Interrupts(); n != 1 {
		t.Errorf("interrupts = %d, want 1", n)
	}
	if s := actStatus(r.m); s != "" {
		t.Errorf("status line = %q, want none", s)
	}
}

func TestKeepKeyInTasksPaneStartsAndStopsTheGoalsWatch(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	r := tuiReposModel(t, fx, nil)
	tuiReposSelectTask(t, r, "g2/v")
	tkkCheckToggle(t, r, "g2", fx.beta)
}

func TestKeepKeyOnNoWatchItemStartsAndStopsTheItemsGoalWatch(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	// g2 is not the goal selected in the Goals pane: the item decides.
	r := tkkNeeds(t, fx, needs.Item{Kind: needs.KindNoWatch, GoalID: "g2", What: "no keeper watch", Key: "k"})
	if g, _ := r.m.goals.selected(); g.ID == "g2" {
		t.Fatal("g2 is selected in Goals; the test would not tell the item's goal apart")
	}
	tkkCheckToggle(t, r, "g2", fx.beta)
}

func TestKeepKeyRefusesOtherNeedsItem(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	r := tkkNeeds(t, fx, needs.Item{Kind: needs.KindApproveTask, GoalID: "g2", TaskID: "g2/v", What: "approve", Key: "a"})
	press(r.m, "k")
	want := "✗ keep watch g2: the selected item is not a goal without a watch; select a no-watch item or the goal in Goals"
	if got := actStatus(r.m); got != want {
		t.Errorf("status line = %q, want %q", got, want)
	}
	if calls := r.f.Calls(); len(calls) != 0 {
		t.Errorf("calls = %+v, want none", calls)
	}
}

func TestKeepKeyIsInTheHelpForTasksAndNeedsYou(t *testing.T) {
	t.Parallel()
	_, rest, _ := strings.Cut(helpText, "\n  Tasks\n")
	tasks, rest, _ := strings.Cut(rest, "\n  Needs you\n")
	needsYou, _, _ := strings.Cut(rest, "\n  Task detail")
	for pane, section := range map[string]string{"Tasks": tasks, "Needs you": needsYou} {
		if !strings.Contains(section, "\n    k ") {
			t.Errorf("the help lacks k under %s:\n%s", pane, section)
		}
	}
}
