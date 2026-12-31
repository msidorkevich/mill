package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// dashOptions are the options of a dashboard model over s with the fake runner.
func dashOptions(t *testing.T, s Store) Options {
	t.Helper()
	return Options{
		Store:        s,
		Paths:        project.PathsAt(t.TempDir()),
		Runner:       NewFakeRunner(),
		Now:          func() time.Time { return clock },
		Getenv:       func(string) string { return "" },
		LookPath:     func(string) (string, error) { return "", errors.New("not found") },
		PollInterval: 5 * time.Millisecond,
	}
}

// dashModel builds a model from opts, sizes it to width x 50 and polls once.
func dashModel(t *testing.T, opts Options, width int) *Model {
	t.Helper()
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: width, Height: 50})
	asyncTick(m, clock)
	return m
}

// dashLines returns the screen's lines without colours.
func dashLines(m *Model) []string { return strings.Split(screen(m), "\n") }

// dashLineWith returns the index of the first line containing all of subs, or -1.
func dashLineWith(lines []string, subs ...string) int {
	for i, l := range lines {
		ok := true
		for _, s := range subs {
			ok = ok && strings.Contains(l, s)
		}
		if ok {
			return i
		}
	}
	return -1
}

// dashRowFor returns the index of the first line with label as a whole word (a pending row
// ends at its label), or -1.
func dashRowFor(lines []string, label string) int {
	for i, l := range lines {
		if strings.Contains(l+" ", " "+label+" ") {
			return i
		}
	}
	return -1
}

// dashChainStore opens a store with g1 (approved: a, b <- a, c <- b, d <- a), a landed.
func dashChainStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Chain", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "Chain", Tasks: []taskspec.Spec{spec("a"), spec("b", "a"), spec("c", "b"), spec("d", "a")}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)
	return s
}

func TestDashboardLayoutStackedAtWidth80(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, seed(t)), 80)
	lines := dashLines(m)
	goals, tasks, need := dashLineWith(lines, " Goals "), dashLineWith(lines, " Tasks · g2 "), dashLineWith(lines, " Needs you ")
	if goals < 0 || tasks < 0 || need < 0 {
		t.Fatalf("a pane title is missing (goals %d, tasks %d, needs %d):\n%s", goals, tasks, need, screen(m))
	}
	if !(goals < tasks && tasks < need) {
		t.Errorf("panes are not stacked Goals, Tasks, Needs you (lines %d, %d, %d):\n%s", goals, tasks, need, screen(m))
	}
	if g := dashLineWith(lines, "> g2"); g <= goals || g >= tasks {
		t.Errorf("the goal list is not under the Goals title:\n%s", screen(m))
	}
	if n := dashLineWith(lines, "nothing needs you"); n <= need {
		t.Errorf("the Needs you pane is not under its title:\n%s", screen(m))
	}
	out := dashLineWith(lines, "┌ output ")
	if out <= need || !strings.HasPrefix(lines[len(lines)-1], "? help") {
		t.Errorf("the output panel and status line are not at the bottom:\n%s", screen(m))
	}
	for _, i := range []int{goals, tasks, need, out} {
		if i >= 0 && (!strings.HasPrefix(lines[i], "┌ ") || lipgloss.Width(lines[i]) != 80) {
			t.Errorf("line %d is not the top border of an 80-column frame: %q", i, lines[i])
		}
	}
	if dashLineWith(lines, "── output") >= 0 {
		t.Errorf("the dashboard has an output title line:\n%s", screen(m))
	}
}

func TestPaneFocusMovesWithTabAndArrows(t *testing.T) {
	t.Parallel()
	m, _ := newModel(t, seed(t))
	steps := []struct {
		key  string
		want int
	}{{"tab", paneTasks}, {"tab", paneNeeds}, {"tab", paneRunning}, {"tab", paneGoals}, {"shift+tab", paneRunning},
		{"right", paneGoals}, {"left", paneRunning}, {"left", paneNeeds}, {"left", paneTasks}}
	for _, s := range steps {
		m.Update(dashKey(s.key))
		if m.focus != s.want {
			t.Fatalf("after %s focus = %d, want %d", s.key, m.focus, s.want)
		}
	}
	// up/down move within the focused pane: the Tasks pane, not the goal list.
	press(m, "down")
	if got := m.tasks.SelectedTask(); got != "g1/b" {
		t.Errorf("down in Tasks selected %q, want g1/b", got)
	}
	if g, _ := m.goals.selected(); g.ID != "g1" {
		t.Errorf("down in Tasks moved the goal selection to %s", g.ID)
	}
}

// dashKey builds the key message of name, including the arrows press does not know.
func dashKey(name string) tea.KeyMsg {
	switch name {
	case "left":
		return tea.KeyMsg{Type: tea.KeyLeft}
	case "right":
		return tea.KeyMsg{Type: tea.KeyRight}
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "shift+tab":
		return tea.KeyMsg{Type: tea.KeyShiftTab}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(name)}
}

func TestProgressBarSpendAndNeedsMark(t *testing.T) {
	t.Parallel()
	s := seed(t)
	startRunning(t, s, false)                            // g1/b spent $1.50
	storetest.SetStatus(t, s, "g1/c", store.TaskDropped) // not counted
	opts := dashOptions(t, s)
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		return []needs.Item{{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/b", Title: "Needs title zz", What: "approve for publishing", Key: "a"}}, nil
	}
	m := dashModel(t, opts, 300) // wide enough for whole goal titles
	lines := dashLines(m)
	g1 := dashLineWith(lines, "g1    ○ approved")
	if g1 < 0 {
		t.Fatalf("no g1 row:\n%s", screen(m))
	}
	if want := "[████░░░░] 1/2    $1.50 ! Build the widget"; !strings.Contains(lines[g1], want) {
		t.Errorf("g1 row = %q, want it to contain %q", lines[g1], want)
	}
	g2 := dashLineWith(lines, "g2    ○ draft")
	if g2 < 0 || !strings.Contains(lines[g2], "[░░░░░░░░] 0/0    $0.00   Polish the docs") {
		t.Errorf("g2 row lacks an empty bar and no needs mark:\n%s", screen(m))
	}
	if g2 > g1 {
		t.Errorf("goals are not newest first:\n%s", screen(m))
	}
	if dashLineWith(lines, "Needs you (1)") < 0 || dashLineWith(lines, "> g1/b — approve for publishing [a]") < 0 || dashLineWith(lines, "Needs title zz") >= 0 {
		t.Errorf("the Needs you pane lacks the item:\n%s", screen(m))
	}
}

func TestDashboardNeedsErrorIsShown(t *testing.T) {
	t.Parallel()
	opts := dashOptions(t, seed(t))
	opts.Needs = func(context.Context) ([]needs.Item, error) { return nil, errors.New("database is locked") }
	m := dashModel(t, opts, 240)
	if !strings.Contains(screen(m), "✗ reading Needs you failed: database is locked") {
		t.Errorf("the Needs error is hidden:\n%s", screen(m))
	}
}

func TestRunningTaskShowsStepAndDuration(t *testing.T) {
	t.Parallel()
	s := seed(t)
	startRunning(t, s, false)
	opts := dashOptions(t, s)
	opts.Now = func() time.Time { return clock.Add(65 * time.Second) } // the attempt started at clock
	m := dashModel(t, opts, 240)
	press(m, "down") // g1
	lines := dashLines(m)
	row := dashLineWith(lines, " b  ")
	if row < 0 {
		t.Fatalf("no row for g1/b:\n%s", screen(m))
	}
	for _, want := range []string{"#2", "$1.50", "▸ implementer 1m05s", "Read /x/main.go"} {
		if !strings.Contains(lines[row], want) {
			t.Errorf("g1/b row %q lacks %q", lines[row], want)
		}
	}
	if c := dashLineWith(lines, "○ c"); c < 0 || strings.Contains(lines[c], "▸") {
		t.Errorf("the pending task shows a step:\n%s", screen(m))
	}
}

func TestRunningGateStageShowsLogLastLine(t *testing.T) {
	t.Parallel()
	s := seed(t)
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "g1/b", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "done", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	opts := dashOptions(t, s)
	opts.Now = func() time.Time { return clock.Add(65 * time.Second) }
	dir := filepath.Join(opts.Paths.Runs, "g1/b", "a1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gate-0.log"), []byte("building\nFAIL pkg\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := dashModel(t, opts, 400)
	press(m, "down", "tab", "down")
	if row := dashLineWith(dashLines(m), " b ", "#1", "▸ gate 1m05s · FAIL pkg (/"); row < 0 {
		t.Errorf("no gate step on g1/b:\n%s", screen(m))
	}
	if got := m.selectedTask(); got != "g1/b" {
		t.Errorf("selected task = %q, want g1/b", got)
	}
}

func TestHighlightMarksDependencyPathAndDependents(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, dashChainStore(t)), 160)
	press(m, "tab", "down") // Tasks pane, select b
	if got := m.tasks.SelectedTask(); got != "g1/b" {
		t.Fatalf("selected %q, want g1/b", got)
	}
	raw := m.tasks.View(100, 20, clock)
	if !strings.Contains(raw, "\x1b[32m") {
		t.Errorf("the tree is not drawn with the graph status colours:\n%q", raw)
	}
	lines := strings.Split(ansiRE.ReplaceAllString(raw, ""), "\n")
	want := map[string]string{"a": markDependency, "b": markSelected, "c": markDependent, "d": " "}
	for label, mark := range want {
		i := dashRowFor(lines, label)
		if i < 0 {
			t.Fatalf("no row for %s:\n%s", label, strings.Join(lines, "\n"))
		}
		if !strings.HasPrefix(lines[i], mark+" ") {
			t.Errorf("row %q: want mark %q", lines[i], mark)
		}
	}
	if !strings.Contains(screen(m), "↑ dependency path  ↓ dependents") {
		t.Errorf("the screen lacks the highlight legend:\n%s", screen(m))
	}
	// Selecting the root marks every other task as a dependent.
	press(m, "up")
	lines = strings.Split(ansiRE.ReplaceAllString(m.tasks.View(100, 20, clock), ""), "\n")
	for _, label := range []string{"b", "c", "d"} {
		if i := dashRowFor(lines, label); i < 0 || !strings.HasPrefix(lines[i], markDependent) {
			t.Errorf("with a selected, %s is not marked as a dependent:\n%s", label, strings.Join(lines, "\n"))
		}
	}
}

func TestRefreshShowsStoreChangeAfterNextTick(t *testing.T) {
	t.Parallel()
	s := seed(t)
	opts := dashOptions(t, s)
	var needsCalls atomic.Int32
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		needsCalls.Add(1)
		return nil, nil
	}
	m := dashModel(t, opts, 240)
	if _, err := s.CreateGoal(context.Background(), "Third thing", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(screen(m), "Third thing") {
		t.Fatal("goal shown before the tick")
	}
	before := needsCalls.Load()
	msg := m.tick()() // fires after PollInterval (milliseconds)
	if _, ok := msg.(tickMsg); !ok {
		t.Fatalf("tick produced %T, want tickMsg", msg)
	}
	_, cmd := m.Update(msg)
	asyncSettle(m, cmd)
	if !strings.Contains(screen(m), "Third thing") {
		t.Errorf("the new goal is missing after the tick:\n%s", screen(m))
	}
	if needsCalls.Load() != before+1 {
		t.Errorf("Needs calls = %d, want %d: every tick re-reads Needs", needsCalls.Load(), before+1)
	}
}

func TestRefreshPollIntervalDefaultsToOneSecond(t *testing.T) {
	t.Parallel()
	opts := dashOptions(t, seed(t))
	opts.PollInterval = 0
	if got := New(opts).opts.PollInterval; got != time.Second {
		t.Errorf("PollInterval = %v, want 1s", got)
	}
}

func TestDashboardEnterOpensDetailAndEscReturns(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seedReview(t))
	press(m, "tab", "down") // Tasks pane: g1/m
	drain(m, press(m, "enter"))
	if m.overlay != overlayDetail {
		t.Fatalf("enter did not open the task detail (overlay = %d)", m.overlay)
	}
	if calls := f.Calls(); len(calls) == 0 || !slices.Equal(calls[0].Args, []string{"task", "show", "g1/m", "--json"}) {
		t.Errorf("calls = %v, want the detail of g1/m", calls)
	}
	drain(m, press(m, "esc"))
	if m.overlay != overlayNone || m.focus != paneTasks {
		t.Errorf("esc did not return to the dashboard (overlay = %d, focus = %d)", m.overlay, m.focus)
	}
	if !strings.Contains(screen(m), "Needs you") {
		t.Errorf("the dashboard is not shown after esc:\n%s", screen(m))
	}
}

func TestPaneTasksApproveKeyActsOnSelectedTask(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seedReview(t))
	press(m, "tab", "down", "a")
	if got, want := lastStart(t, f), []string{"review", "approve", "g1/m"}; !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
}

func TestDashboardTreeShowsRunningPhase(t *testing.T) {
	t.Parallel()
	s := seed(t)
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g1/c", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	m := dashModel(t, dashOptions(t, s), 240)
	press(m, "down") // g1
	lines := dashLines(m)
	if row := dashLineWith(lines, "◐ b ", "running (gate)"); row < 0 {
		t.Errorf("no gate phase on g1/b:\n%s", screen(m))
	}
	if row := dashLineWith(lines, "● c ", "running (implement)"); row < 0 {
		t.Errorf("no implement phase on g1/c:\n%s", screen(m))
	}
}

func TestDashboardWrapsWaitsForList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Waits", nil)
	if err != nil {
		t.Fatal(err)
	}
	waits := []string{"first-long-dependency", "second-long-dependency", "third-long-dependency", "fourth-long-dependency", "fifth-long-dependency"}
	tasks := []taskspec.Spec{spec("base")}
	for _, w := range waits {
		tasks = append(tasks, spec(w))
	}
	tasks = append(tasks, spec("joiner", append([]string{"base"}, waits...)...))
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "Waits", Tasks: tasks}); err != nil {
		t.Fatal(err)
	}
	m := dashModel(t, dashOptions(t, s), 80)
	press(m, "down") // g1
	lines := dashLines(m)
	row := dashLineWith(lines, "○ joiner", "+ waits for")
	if row < 0 {
		t.Fatalf("no waits-for on joiner:\n%s", screen(m))
	}
	if strings.Contains(lines[row], "pending") {
		t.Errorf("pending row shows its status word: %q", lines[row])
	}
	end := row
	for end+1 < len(lines) && strings.HasPrefix(lines[end+1], "│      ") && !strings.Contains(lines[end+1], "○") {
		end++
	}
	if end == row {
		t.Fatalf("waits-for list not wrapped:\n%s", screen(m))
	}
	block := strings.Join(lines[row:end+1], "\n")
	for _, w := range waits {
		if !strings.Contains(block, w) {
			t.Errorf("%s cut off from the waits-for list:\n%s", w, block)
		}
	}
	for _, l := range lines[row : end+1] {
		if n := len([]rune(l)); n > 80 {
			t.Errorf("line wider than the pane (%d): %q", n, l)
		}
	}
}
