package tui

import (
	"context"
	"io"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/store"
)

// fltModel is the dashboard over s at width x height, drawing its frames in 256 colours.
func fltModel(t *testing.T, s Store, width, height int) (*Model, *lipgloss.Renderer) {
	t.Helper()
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.ANSI256)
	opts := dashOptions(t, s)
	opts.Renderer = r
	m := dashModel(t, opts, width)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m, r
}

// fltFind is the line and column (in cells) where sub first appears; the test fails without it.
func fltFind(t *testing.T, lines []string, sub string) (row, col int) {
	t.Helper()
	for i, l := range lines {
		if before, _, ok := strings.Cut(l, sub); ok {
			return i, lipgloss.Width(before)
		}
	}
	t.Fatalf("%q is not on the screen:\n%s", sub, strings.Join(lines, "\n"))
	return 0, 0
}

// fltBottom is the first line after top that starts a bottom border at column 0.
func fltBottom(t *testing.T, lines []string, top int) int {
	t.Helper()
	for i := top + 1; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "└") {
			return i
		}
	}
	t.Fatalf("the frame starting on line %d has no bottom border:\n%s", top, strings.Join(lines, "\n"))
	return 0
}

// fltCheckFrameLines asserts that every line between the header and the status line belongs to
// a frame and is exactly width cells.
func fltCheckFrameLines(t *testing.T, lines []string, width int) {
	t.Helper()
	for i := 1; i < len(lines)-1; i++ {
		l := []rune(lines[i])
		if lipgloss.Width(lines[i]) != width || !strings.ContainsRune("┌│└", l[0]) || !strings.ContainsRune("┐│┘", l[len(l)-1]) {
			t.Errorf("line %d is not a %d-column frame line: %q", i, width, lines[i])
		}
	}
	if !strings.HasPrefix(lines[len(lines)-1], "? help") {
		t.Errorf("the last line is not the status line: %q", lines[len(lines)-1])
	}
}

func fltCheckWide(t *testing.T, width, height int) {
	t.Helper()
	m, _ := fltModel(t, seed(t), width, height)
	lines := dashLines(m)
	// One line of the terminal stays free for an error message.
	if len(lines) != height-1 {
		t.Fatalf("the screen has %d lines, want %d:\n%s", len(lines), height-1, screen(m))
	}
	fltCheckFrameLines(t, lines, width)

	goals, goalsCol := fltFind(t, lines, "┌ Goals ")
	if goals != 1 || goalsCol != 0 {
		t.Errorf("Goals frame starts at line %d column %d, want line 1 column 0:\n%s", goals, goalsCol, screen(m))
	}
	_, goalsRight := fltFind(t, lines[goals:goals+1], "┐")
	output, outputCol := fltFind(t, lines, "┌ output ")
	if output != goals || outputCol != goalsRight+1 {
		t.Errorf("output frame starts at line %d column %d, want line %d column %d:\n%s",
			output, outputCol, goals, goalsRight+1, screen(m))
	}

	topBottom := fltBottom(t, lines, goals)
	tasks, tasksCol := fltFind(t, lines, "┌ Tasks ")
	if tasks != topBottom+1 || tasksCol != 0 {
		t.Errorf("Tasks frame starts at line %d column %d, want line %d column 0:\n%s",
			tasks, tasksCol, topBottom+1, screen(m))
	}
	tasksBottom := fltBottom(t, lines, tasks)
	needs, needsCol := fltFind(t, lines, "┌ Needs you ")
	if needs != tasksBottom+1 || needsCol != 0 {
		t.Errorf("Needs you frame starts at line %d column %d, want line %d column 0:\n%s",
			needs, needsCol, tasksBottom+1, screen(m))
	}
	if b := fltBottom(t, lines, needs); b != len(lines)-2 {
		t.Errorf("Needs you frame ends on line %d, want %d just above the status line:\n%s", b, len(lines)-2, screen(m))
	}

	// The header and status line take their share, so allow a little under 30% of the height.
	if h, want := topBottom-goals+1, height*30/100; h < 8 || h < want-2 || h > want+1 {
		t.Errorf("the top row is %d lines, want about %d and at least 8", h, want)
	}
	if h := tasksBottom - tasks + 1; h < 6 {
		t.Errorf("the Tasks frame is %d lines, want at least 6", h)
	}
}

func TestDashboardFramesAt200x50(t *testing.T) {
	t.Parallel()
	fltCheckWide(t, 200, 50)
}

func TestDashboardFramesAt160x40(t *testing.T) {
	t.Parallel()
	fltCheckWide(t, 160, 40)
}

func TestDashboardGoalRowsNotTruncatedAt160(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := seed(t)
	const title = "Rework the dashboard so that every pane sits in its own frame"
	g, err := s.CreateGoal(ctx, title, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, g.ID, store.GoalBlocked, "waiting"); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "g1/a", 1, "worker")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "done", budget.Usage{CostUSD: 12345.67}, false, "", ""); err != nil {
		t.Fatal(err)
	}

	m, _ := fltModel(t, s, 160, 40)
	lines := dashLines(m)
	top, _ := fltFind(t, lines, "┌ Goals ")
	_, right := fltFind(t, lines[top:top+1], "┐")
	bottom := fltBottom(t, lines, top)
	var inside []string // the Goals frame's lines without its sides
	for _, l := range lines[top+1 : bottom] {
		inside = append(inside, string([]rune(l)[1:right]))
	}

	for _, want := range [][]string{
		{"g1", "○ approved", "1/3", "$12345.67"},
		{"g2", "○ draft", "0/0", "$0.00"},
		{g.ID, "✖ blocked", "0/0", "$0.00"},
	} {
		row, _ := fltFind(t, inside, " "+want[0]+" ")
		for _, cell := range want[1:] {
			if !strings.Contains(inside[row], " "+cell+" ") {
				t.Errorf("the row of %s lacks %q: %q", want[0], cell, inside[row])
			}
		}
	}

	row, _ := fltFind(t, inside, " "+g.ID+" ")
	at := strings.Index(inside[row], title[:10])
	if at < 0 {
		t.Fatalf("the row of %s lacks its title: %q", g.ID, inside[row])
	}
	got := strings.TrimRight(inside[row][at:], " ")
	cut, ok := strings.CutSuffix(got, "…")
	if !ok || !strings.HasPrefix(title, cut) || lipgloss.Width(got) > 40 {
		t.Errorf("the long title shows as %q (%d cells), want a prefix ending in … within 40 cells", got, lipgloss.Width(got))
	}
}

func TestDashboardStackedFramesAt100x30(t *testing.T) {
	t.Parallel()
	m, _ := fltModel(t, seed(t), 100, 30)
	lines := dashLines(m)
	if len(lines) != 29 { // one line of the terminal stays free for an error message
		t.Fatalf("the screen has %d lines, want 29:\n%s", len(lines), screen(m))
	}
	fltCheckFrameLines(t, lines, 100)
	next := 1 // the line the next frame starts on
	for _, name := range []string{"Goals", "Tasks", "Needs you", "output"} {
		row, col := fltFind(t, lines, "┌ "+name+" ")
		if row != next || col != 0 {
			t.Errorf("%s frame starts at line %d column %d, want line %d column 0:\n%s", name, row, col, next, screen(m))
		}
		next = fltBottom(t, lines, row) + 1
	}
	if next != len(lines)-1 {
		t.Errorf("the output frame ends on line %d, want %d just above the status line:\n%s", next-1, len(lines)-2, screen(m))
	}
}

func TestDashboardFocusedPaneBorderHighlighted(t *testing.T) {
	t.Parallel()
	m, r := fltModel(t, seed(t), 160, 40)
	st := newFrameStyles(r)
	// The escape sequence each style puts in front of a border character.
	focus, _, _ := strings.Cut(st.focus.Render("┌"), "┌")
	blur, _, _ := strings.Cut(st.blur.Render("┌"), "┌")
	if focus == "" || blur == "" || focus == blur {
		t.Fatalf("focus %q and blur %q are not two distinct styles", focus, blur)
	}
	press(m, "tab")
	view := m.View()
	for name, want := range map[string]string{"Goals": blur, "Tasks": focus, "Needs you": blur, "output": blur} {
		if !strings.Contains(view, want+"┌ "+name+" ") {
			t.Errorf("the %s top border does not start with %q:\n%q", name, want, view)
		}
	}
}
