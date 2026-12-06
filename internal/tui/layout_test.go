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

// lytStatusRow is the line of the status line ("? help ..."), or -1.
func lytStatusRow(lines []string) int {
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "? help") {
			return i
		}
	}
	return -1
}

// lytTitles returns the line and column where each pane title starts.
func lytTitles(t *testing.T, m *Model) (lines []string, rows, cols map[string]int) {
	t.Helper()
	lines = dashLines(m)
	rows, cols = map[string]int{}, map[string]int{}
	for name, sub := range map[string]string{"Goals": " Goals ", "Tasks": " Tasks · g2 ", "Needs you": " Needs you ", "output": "── output"} {
		r := lytRow(lines, sub)
		if r < 0 {
			t.Fatalf("pane title %q is missing:\n%s", name, screen(m))
		}
		rows[name], cols[name] = r, lytCol(lines[r], sub)
	}
	return lines, rows, cols
}

func TestDashboardLayoutWideTasksFullWidthBelowTopRow(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, seed(t)), 160)
	m.Update(tea.WindowSizeMsg{Width: 160, Height: 40})
	lines, rows, cols := lytTitles(t, m)
	// Line 0 is the header; the panes get 37 lines (the terminal height minus 3).
	// The top row is 40% of that (14 lines), so Tasks starts on line 1+14.
	wantRows := map[string]int{"Goals": 1, "output": 1, "Needs you": 1, "Tasks": 15}
	// Goals 25% of the width at the left edge, output 30% next, Needs you the rest;
	// Tasks spans the full width from the left edge.
	wantCols := map[string]int{"Goals": 0, "output": 41, "Needs you": 90, "Tasks": 0}
	for name := range wantRows {
		if rows[name] != wantRows[name] || cols[name] != wantCols[name] {
			t.Errorf("%s title starts at line %d column %d, want line %d column %d:\n%s",
				name, rows[name], cols[name], wantRows[name], wantCols[name], screen(m))
		}
	}
	if o := cols["output"]; o < 160*20/100 || o > 160*30/100 {
		t.Errorf("output starts at column %d, want about 25%% of the width", o)
	}
	if n := cols["Needs you"]; n < 160*50/100 || n > 160*60/100 {
		t.Errorf("Needs you starts at column %d, want about 55%% of the width", n)
	}
	tasks := rows["Tasks"]
	if strings.Contains(lines[tasks], "Needs you") || strings.Contains(lines[tasks], "Goals") || strings.Contains(lines[tasks], "output") {
		t.Errorf("Tasks row shares its line with another pane: %q", lines[tasks])
	}
	status := lytStatusRow(lines)
	if status < 0 {
		t.Fatalf("status line is missing:\n%s", screen(m))
	}
	// The Tasks pane runs from its title line up to (not including) the status line.
	if h := status - tasks; h < 6 {
		t.Errorf("Tasks pane is %d lines including its title, want at least 6", h)
	}
	if status != len(lines)-1 {
		t.Errorf("status line is on line %d, want the last line %d:\n%s", status, len(lines)-1, screen(m))
	}
}

func TestDashboardLayoutStackedAtWidth100(t *testing.T) {
	t.Parallel()
	m := dashModel(t, dashOptions(t, seed(t)), 100)
	m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	_, rows, cols := lytTitles(t, m)
	// Stacked: every title starts at the left edge, each on its own line, in the order
	// Goals, Tasks, Needs you, output.
	wantRows := map[string]int{"Goals": 1, "Tasks": 5, "Needs you": 16, "output": 20}
	for name, want := range wantRows {
		if rows[name] != want || cols[name] != 0 {
			t.Errorf("%s title starts at line %d column %d, want line %d column 0:\n%s",
				name, rows[name], cols[name], want, screen(m))
		}
	}
	if !(rows["Goals"] < rows["Tasks"] && rows["Tasks"] < rows["Needs you"] && rows["Needs you"] < rows["output"]) {
		t.Errorf("panes are not stacked Goals, Tasks, Needs you, output (%v):\n%s", rows, screen(m))
	}
}
