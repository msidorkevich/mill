package tui

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/msidorkevich/mill/internal/nowrun"
)

// rpnSource is a fake Options.Running: it returns its rows, or err when set.
type rpnSource struct {
	mu    sync.Mutex
	rows  []nowrun.Row
	err   error
	calls int
}

func (s *rpnSource) set(rows []nowrun.Row, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rows, s.err = rows, err
}

func (s *rpnSource) read(context.Context) ([]nowrun.Row, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return append([]nowrun.Row(nil), s.rows...), nil
}

// rpnClock is an injected clock the test moves.
type rpnClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *rpnClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *rpnClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// rpnRows are a repository command, an agent on g1/b and a waiting g1/c.
func rpnRows() []nowrun.Row {
	return []nowrun.Row{
		{Kind: nowrun.KindCommand, What: "sync", State: "running", Since: clock.Add(-90 * time.Second)},
		{Kind: nowrun.KindAgent, TaskID: "g1/b", What: "worker", State: "#1", Since: clock.Add(-2 * time.Minute)},
		{Kind: nowrun.KindWait, TaskID: "g1/c", Waits: "dependency g1/b"},
	}
}

// rpnModel is the seeded dashboard at width x height with src as Options.Running and the clock
// c, read once.
func rpnModel(t *testing.T, src *rpnSource, c *rpnClock, width, height int) *Model {
	t.Helper()
	opts := dashOptions(t, seed(t))
	opts.Running = src.read
	opts.Now = c.Now
	m := dashModel(t, opts, width)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m
}

// rpnFrameModel is the dashboard of opts at width x height, drawing its frames in 256 colours.
func rpnFrameModel(t *testing.T, opts Options, width, height int) (*Model, *lipgloss.Renderer) {
	t.Helper()
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.ANSI256)
	opts.Renderer = r
	m := dashModel(t, opts, width)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m, r
}

func TestRunningPaneListsTheRowsOfOptionsRunning(t *testing.T) {
	t.Parallel()
	src := &rpnSource{rows: rpnRows()}
	c := &rpnClock{now: clock}
	m := rpnModel(t, src, c, 160, 40)
	if len(m.snap.RunningNow) != 3 {
		t.Fatalf("snapshot has %d Running now rows, want 3: %+v", len(m.snap.RunningNow), m.snap.RunningNow)
	}
	out := screen(m)
	for _, r := range rpnRows() {
		if line := nowrun.Line(r, clock); !strings.Contains(out, line) {
			t.Errorf("the screen lacks %q:\n%s", line, out)
		}
	}
	if !strings.Contains(out, "┌ Running now (3) ") {
		t.Errorf("the screen lacks the Running now (3) title:\n%s", out)
	}

	// Needs falls due again after NeedsRefresh: the rows are read again, at the new time.
	c.add(defaultNeedsRefresh)
	asyncTick(m, c.Now())
	if line := nowrun.Line(rpnRows()[1], c.Now()); !strings.Contains(screen(m), line) {
		t.Errorf("after NeedsRefresh the screen lacks %q:\n%s", line, screen(m))
	}
}

func TestRunningPaneKeepsRowsWhenTheReadFails(t *testing.T) {
	t.Parallel()
	src := &rpnSource{rows: rpnRows()}
	c := &rpnClock{now: clock}
	m := rpnModel(t, src, c, 160, 40)
	src.set(nil, errors.New("database is locked"))
	asyncSettle(m, m.poll())
	if len(m.snap.RunningNow) != 3 || m.snap.RunningNowErr == nil {
		t.Fatalf("after a failed read RunningNow = %+v, err %v; want the 3 old rows and the error", m.snap.RunningNow, m.snap.RunningNowErr)
	}
	out := screen(m)
	if !strings.Contains(out, "✗ reading what runs failed: database is locked") {
		t.Errorf("the screen lacks the failure line:\n%s", out)
	}
	if line := nowrun.Line(rpnRows()[2], clock); !strings.Contains(out, line) {
		t.Errorf("the screen lacks the kept row %q:\n%s", line, out)
	}
}

func TestRunningPaneShowsNothingRunningWithoutRows(t *testing.T) {
	t.Parallel()
	m := rpnModel(t, &rpnSource{}, &rpnClock{now: clock}, 160, 40)
	if out := screen(m); !strings.Contains(out, "nothing running") || !strings.Contains(out, "┌ Running now (0) ") {
		t.Errorf("the empty pane does not say nothing running:\n%s", out)
	}
}

func TestRunningPaneViewCutsLinesToTheWidth(t *testing.T) {
	t.Parallel()
	p := &runningPane{}
	p.set(snapshot{RunningNow: rpnRows()})
	now := clock.Add(time.Minute)
	lines := strings.Split(p.View(20, 10, now), "\n")
	if len(lines) != 3 {
		t.Fatalf("View drew %d lines, want 3: %q", len(lines), lines)
	}
	for i, r := range rpnRows() {
		mark := "  "
		if i == 0 {
			mark = "> "
		}
		if want := truncate(mark+nowrun.Line(r, now), 20); lines[i] != want || lipgloss.Width(lines[i]) > 20 {
			t.Errorf("line %d = %q, want %q (at most 20 cells)", i, lines[i], want)
		}
	}
	p.set(snapshot{RunningNow: rpnRows(), RunningNowErr: errors.New("boom")})
	if out := p.View(200, 10, now); !strings.HasPrefix(out, "✗ reading what runs failed: boom\n") {
		t.Errorf("View with an error = %q, want the failure line first", out)
	}
	p.set(snapshot{})
	if out := p.View(200, 10, now); out != "nothing running" {
		t.Errorf("View without rows = %q, want nothing running", out)
	}
}

func TestRunningPaneTabFocusesItWithTheFocusStyle(t *testing.T) {
	t.Parallel()
	src := &rpnSource{rows: rpnRows()}
	for _, width := range []int{160, 100} {
		opts := dashOptions(t, seed(t))
		opts.Running = src.read
		m, r := rpnFrameModel(t, opts, width, 40)
		st := newFrameStyles(r)
		focus, _, _ := strings.Cut(st.focus.Render("┌"), "┌")
		blur, _, _ := strings.Cut(st.blur.Render("┌"), "┌")
		press(m, "tab", "tab", "tab")
		if m.focus != paneRunning {
			t.Fatalf("width %d: after three tabs focus = %d, want the Running now pane", width, m.focus)
		}
		view := m.View()
		if !strings.Contains(view, focus+"┌ Running now (3) ") {
			t.Errorf("width %d: the Running now border does not use the focus style:\n%q", width, view)
		}
		if !strings.Contains(view, blur+"┌ Needs you ") {
			t.Errorf("width %d: Needs you is not blurred:\n%q", width, view)
		}
		press(m, "shift+tab")
		if m.focus != paneNeeds {
			t.Errorf("width %d: shift-tab from Running now focused %d, want Needs you", width, m.focus)
		}
	}
}

func TestRunningPaneEnterOpensTheTaskDetail(t *testing.T) {
	t.Parallel()
	m := rpnModel(t, &rpnSource{rows: rpnRows()}, &rpnClock{now: clock}, 160, 40)
	press(m, "tab", "tab", "tab", "down") // Running now: the agent row of g1/b
	if got := m.running.SelectedTask(); got != "g1/b" {
		t.Fatalf("selected Running now task = %q, want g1/b", got)
	}
	drain(m, press(m, "enter"))
	if m.overlay != overlayDetail || m.detail.SelectedTask() != "g1/b" {
		t.Errorf("enter opened overlay %d with task %q, want the detail of g1/b", m.overlay, m.detail.SelectedTask())
	}
}

func TestRunningPaneEnterOnARepositoryCommandOpensNothing(t *testing.T) {
	t.Parallel()
	m := rpnModel(t, &rpnSource{rows: rpnRows()}, &rpnClock{now: clock}, 160, 40)
	press(m, "tab", "tab", "tab") // Running now: the repository sync command
	if got := m.running.SelectedTask(); got != "" {
		t.Fatalf("selected Running now task = %q, want none (a repository command)", got)
	}
	before := m.cmds.render(0, 0)
	cmd := press(m, "enter")
	drain(m, cmd)
	if cmd != nil || m.overlay != overlayNone {
		t.Errorf("enter on a repository command returned %v and opened overlay %d, want nothing", cmd, m.overlay)
	}
	if after := m.cmds.render(0, 0); after != before {
		t.Errorf("enter on a repository command wrote to the output panel:\n%s", after)
	}
}

// rpnGrouped are rpnRows under the headers nowrun.Rows gives them, with a second waiting task.
func rpnGrouped() []nowrun.Row {
	r := rpnRows()
	return []nowrun.Row{
		{Kind: nowrun.KindHeader, What: "Running (2)"}, r[0], r[1],
		{Kind: nowrun.KindHeader, What: "Blocked, clears by itself (1)"}, r[2],
		{Kind: nowrun.KindHeader, What: "Needs you (1)"}, {Kind: nowrun.KindWait, TaskID: "g1/d", Waits: "the operator"},
	}
}

func TestRunningPaneCursorSkipsHeaderLines(t *testing.T) {
	t.Parallel()
	m := rpnModel(t, &rpnSource{rows: rpnGrouped()}, &rpnClock{now: clock}, 160, 40)
	out := screen(m)
	if !strings.Contains(out, "┌ Running now (4) ") {
		t.Errorf("the title does not count the 4 rows without their headers:\n%s", out)
	}
	for _, r := range rpnGrouped() {
		if line := nowrun.Line(r, clock); !strings.Contains(out, line) {
			t.Errorf("the screen lacks %q:\n%s", line, out)
		}
	}
	press(m, "tab", "tab", "tab")
	selected := func() string {
		for _, l := range strings.Split(m.running.View(100, 20, clock), "\n") {
			if strings.HasPrefix(l, markSelected+" ") {
				return strings.TrimPrefix(l, markSelected+" ")
			}
		}
		return ""
	}
	rows := []nowrun.Row{rpnGrouped()[1], rpnGrouped()[2], rpnGrouped()[4], rpnGrouped()[6]}
	for i, r := range rows {
		if i > 0 {
			press(m, "down")
		}
		if got, want := selected(), nowrun.Line(r, clock); got != want {
			t.Errorf("after %d downs the cursor is on %q, want %q", i, got, want)
		}
	}
	press(m, "up")
	drain(m, press(m, "enter"))
	if m.overlay != overlayDetail || m.detail.SelectedTask() != "g1/c" {
		t.Errorf("enter opened overlay %d with task %q, want the detail of g1/c", m.overlay, m.detail.SelectedTask())
	}
}

func TestRunningPaneScrollsToTheCursorRowPastHeaders(t *testing.T) {
	t.Parallel()
	p := &runningPane{}
	p.set(snapshot{RunningNow: rpnGrouped()})
	p.move(3)
	lines := strings.Split(p.View(100, 2, clock), "\n")
	if len(lines) != 2 || lines[0] != "Needs you (1)" || !strings.HasPrefix(lines[1], markSelected+" g1/d") {
		t.Errorf("a pane of 2 lines shows %q, want the header and the selected row of g1/d", lines)
	}
}
