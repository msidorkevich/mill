package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
)

// lytCol is the display column where sub first appears in line, or -1.
func lytCol(line, sub string) int {
	i := strings.Index(line, sub)
	if i < 0 {
		return -1
	}
	return len([]rune(line[:i]))
}

// lytRow is the first line containing sub, or -1.
func lytRow(lines []string, sub string) int { return dashLineWith(lines, sub) }

func TestDashboardLayoutWideNeedsBesideOutput(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, seed(t)), 160)
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	lines := dashLines(m)
	goals, tasks := lytRow(lines, " Goals "), lytRow(lines, " Tasks · g2 ")
	needs, out := lytRow(lines, " Needs you "), lytRow(lines, "── output")
	if goals < 0 || tasks < 0 || needs < 0 || out < 0 {
		t.Fatalf("a pane title is missing:\n%s", screen(m))
	}
	if goals != tasks {
		t.Errorf("Goals and Tasks are not on one row:\n%s", screen(m))
	}
	if needs != out || needs <= goals {
		t.Errorf("Needs you is not beside the output panel below the top row:\n%s", screen(m))
	}
	if strings.Contains(lines[goals], "Needs you") {
		t.Errorf("Needs you is still in the top row: %q", lines[goals])
	}
	if lytCol(lines[out], "── output") >= lytCol(lines[needs], "Needs you") {
		t.Errorf("output is not left of Needs you: %q", lines[out])
	}
	if g, ts := lytCol(lines[goals], "Goals"), lytCol(lines[goals], "Tasks"); ts <= g || ts < 160*35/100 || ts > 160*45/100 {
		t.Errorf("Tasks starts at column %d, want about 40%% of the width", ts)
	}
	// Output takes the first 40% of the bottom row, so Needs you starts near column 40% and
	// spans the remaining 60%.
	if n := lytCol(lines[needs], "Needs you"); n < 160*35/100 || n > 160*45/100 {
		t.Errorf("Needs you starts at column %d, want about 40%% of the width (Needs you about 60%% wide)", n)
	}
	if bottom := len(lines) - 1 - out; bottom < 6 {
		t.Errorf("bottom row is %d lines, want at least 6", bottom)
	}
	if !strings.HasPrefix(lines[len(lines)-1], "? help") {
		t.Errorf("status line is not at the bottom:\n%s", screen(m))
	}
}

func TestDashboardLayoutStackedAtWidth100(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, seed(t)), 100)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	lines := dashLines(m)
	goals, tasks := lytRow(lines, " Goals "), lytRow(lines, " Tasks · g2 ")
	needs, out := lytRow(lines, " Needs you "), lytRow(lines, "── output")
	if goals < 0 || tasks < 0 || needs < 0 || out < 0 {
		t.Fatalf("a pane title is missing:\n%s", screen(m))
	}
	if !(goals < tasks && tasks < needs && needs < out) {
		t.Errorf("panes are not stacked Goals, Tasks, Needs you, output (%d, %d, %d, %d):\n%s", goals, tasks, needs, out, screen(m))
	}
}
