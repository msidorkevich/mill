package tui

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runExitWaitCode is the code of every command waitDetached returns.
var runExitWaitCode = reflect.ValueOf(waitDetached(detachedExitMsg{}, nil)).Pointer()

// runExitIsWait reports whether cmd waits for a detached run's exit. It blocks until the run
// exits, which a fake run does only when the test calls FakeRunner.ExitDetached, so the
// helpers that run every command (drain, asyncSettle) skip it.
func runExitIsWait(cmd tea.Cmd) bool {
	return cmd != nil && reflect.ValueOf(cmd).Pointer() == runExitWaitCode
}

// runExitHookEnvLine is the last line a run that cannot start its hooks logs.
const runExitHookEnvLine = "mill run: hook_env names GITHUB_TOKEN, which is not set in this shell; export it or remove it from hook_env"

// runExitWaits runs cmd as drain does, feeding the messages back to m, and returns the
// commands that wait for a detached run's exit instead of running them.
func runExitWaits(m *Model, cmd tea.Cmd) []tea.Cmd {
	if cmd == nil {
		return nil
	}
	if runExitIsWait(cmd) {
		return []tea.Cmd{cmd}
	}
	var waits []tea.Cmd
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			waits = append(waits, runExitWaits(m, c)...)
		}
	case procDoneMsg, snapshotMsg:
		_, next := m.Update(msg)
		waits = append(waits, runExitWaits(m, next)...)
	}
	return waits
}

// runExitOneWait fails unless cmd yields exactly one wait for a detached run's exit.
func runExitOneWait(t *testing.T, m *Model, cmd tea.Cmd) tea.Cmd {
	t.Helper()
	waits := runExitWaits(m, cmd)
	if len(waits) != 1 {
		t.Fatalf("got %d waits for the run's exit, want 1", len(waits))
	}
	return waits[0]
}

// runExitLog writes the run log of goal under the dashboard's repository.
func runExitLog(t *testing.T, m *Model, goal, text string) {
	t.Helper()
	path := filepath.Join(m.opts.Paths.Root, ".mill", "runs", goal+"-run.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// runExitDeliver makes the fake run of goal exit with code, waits for wait to see it and feeds
// the exit to m.
func runExitDeliver(t *testing.T, r *actRig, wait tea.Cmd, goal string, code int) {
	t.Helper()
	r.f.ExitDetached("run "+goal, code)
	got := make(chan tea.Msg, 1)
	go func() { got <- wait() }()
	msg := testenv.Receive(t, "the run's exit", got)
	if _, ok := msg.(detachedExitMsg); !ok {
		t.Fatalf("the wait yielded %T, want detachedExitMsg", msg)
	}
	_, next := r.m.Update(msg)
	drain(r.m, next)
}

// runExitItems returns the Needs you items of the dashboard's own failed runs.
func runExitItems(m *Model) []needs.Item {
	var out []needs.Item
	for _, it := range m.needs.items {
		if it.Kind == kindRunExited {
			out = append(out, it)
		}
	}
	return out
}

// runExitWantFailure fails unless the status line, the output panel and Needs you report the
// failed run of goal with the hook_env line.
func runExitWantFailure(t *testing.T, m *Model, goal string) {
	t.Helper()
	want := "mill run " + goal + " exited with code 1: " + runExitHookEnvLine + "; log .mill/runs/" + goal + "-run.log"
	if s := actStatus(m); s != "✗ "+want {
		t.Errorf("status line = %q, want %q", s, "✗ "+want)
	}
	if p := m.cmds.render(0, 0); !strings.Contains(p, "✗ "+want) {
		t.Errorf("output panel lacks %q:\n%s", "✗ "+want, p)
	}
	items := runExitItems(m)
	if len(items) != 1 {
		t.Fatalf("Needs you lists %d failed runs, want 1: %+v", len(items), m.needs.items)
	}
	it := items[0]
	if it.GoalID != goal || it.Key != "R" || it.What != want+"; fix the cause and press R" {
		t.Errorf("Needs you item = %+v, want goal %s, key R and what %q", it, goal, want+"; fix the cause and press R")
	}
}

func TestRunExitAfterApprovingGoalIsReported(t *testing.T) {
	t.Parallel()
	s := actStore(t)
	r := actModel(t, s)
	r.m.Update(tea.WindowSizeMsg{Width: 400, Height: 60})
	press(r.m, "tab", "tab") // the approve-the-plan item of g2 sorts first
	drain(r.m, press(r.m, "A"))
	// The fake runner runs no `mill plan approve`: approve g2 as it does.
	if err := s.ApproveGoal(context.Background(), "g2", plan.Plan{Goal: "Draft", Tasks: []taskspec.Spec{spec("d")}}); err != nil {
		t.Fatal(err)
	}
	asyncSettle(r.m, r.m.poll())
	press(r.m, "tab", "tab") // past Running now, back to Goals: g2, the newest goal, is selected
	if g, ok := r.m.goals.selected(); !ok || g.ID != "g2" {
		t.Fatalf("selected goal = %q, want g2", g.ID)
	}
	wait := runExitOneWait(t, r.m, press(r.m, "R"))
	runExitLog(t, r.m, "g2", "mill run: starting g2\n"+runExitHookEnvLine+"\n\n")

	runExitDeliver(t, r, wait, "g2", 1)
	runExitWantFailure(t, r.m, "g2")
}

func TestRunExitFromRunKeyIsReportedUntilRunAgain(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	r.m.Update(tea.WindowSizeMsg{Width: 400, Height: 60})
	runGoalSelect(t, r, needs.KindRunGoal)
	wait := runExitOneWait(t, r.m, press(r.m, "R"))
	runExitLog(t, r.m, "g1", runExitHookEnvLine+"\n")

	runExitDeliver(t, r, wait, "g1", 1)
	runExitWantFailure(t, r.m, "g1")
	if v := screen(r.m); !strings.Contains(v, "fix the cause and press R") {
		t.Errorf("the Needs you pane does not list the failed run:\n%s", v)
	}

	asyncSettle(r.m, r.m.poll()) // a refresh of Options.Needs keeps the dashboard's own item
	if items := runExitItems(r.m); len(items) != 1 {
		t.Fatalf("after a refresh Needs you lists %d failed runs, want 1", len(items))
	}
	for range len(r.m.needs.items) { // R on the failed run's item starts the run again
		if _, it := r.m.needs.selected(); it.Kind == kindRunExited {
			break
		}
		press(r.m, "up")
	}
	if _, it := r.m.needs.selected(); it.Kind != kindRunExited {
		t.Fatal("the failed run's item cannot be selected in Needs you")
	}
	runExitOneWait(t, r.m, press(r.m, "R"))
	if n := len(detachedStarts(r.f)); n != 2 {
		t.Fatalf("detached starts = %d, want 2", n)
	}
	if items := runExitItems(r.m); len(items) != 0 {
		t.Errorf("Needs you still lists the failed run after R started it again: %+v", items)
	}
	if v := screen(r.m); strings.Contains(v, "fix the cause and press R") {
		t.Errorf("the Needs you pane still lists the failed run:\n%s", v)
	}
}

func TestRunExitNotYetShowsRunning(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seed(t))
	wait := press(m, "R")
	if !runExitIsWait(wait) {
		t.Fatal("R did not return the wait for the run's exit")
	}
	want := "▶ mill run g1: running (pid 4242); log .mill/runs/g1-run.log"
	if v := screen(m); !strings.Contains(v, want) {
		t.Errorf("output panel lacks %q:\n%s", want, v)
	}
	if len(detachedStarts(f)) != 1 {
		t.Errorf("detached starts = %+v, want one", detachedStarts(f))
	}
}

func TestRunExitZeroAddsNothingToNeeds(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	r.m.Update(tea.WindowSizeMsg{Width: 400, Height: 60})
	runGoalSelect(t, r, needs.KindRunGoal)
	before := len(r.m.needs.items)
	wait := runExitOneWait(t, r.m, press(r.m, "R"))
	runExitLog(t, r.m, "g1", "mill run: all done\n")

	runExitDeliver(t, r, wait, "g1", 0)
	if n := len(r.m.needs.items); n != before || len(runExitItems(r.m)) != 0 {
		t.Errorf("Needs you lists %d items after exit 0, want the %d of before: %+v", n, before, r.m.needs.items)
	}
	if s := actStatus(r.m); s != "" {
		t.Errorf("status line = %q, want no failure", s)
	}
	want := "✓ mill run g1: exit code 0; log .mill/runs/g1-run.log"
	if p := r.m.cmds.render(0, 0); !strings.Contains(p, want) {
		t.Errorf("output panel lacks %q:\n%s", want, p)
	}
}
