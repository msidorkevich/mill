package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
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

// lytTitles returns the line and column where each pane's frame starts: its top border, with
// the title in " title ".
func lytTitles(t *testing.T, m *Model) (lines []string, rows, cols map[string]int) {
	t.Helper()
	lines = dashLines(m)
	rows, cols = map[string]int{}, map[string]int{}
	for name, sub := range map[string]string{"Goals": " Goals ", "Tasks": " Tasks · g2 ", "Needs you": " Needs you ", "output": " output "} {
		r := lytRow(lines, "┌"+sub)
		if r < 0 {
			t.Fatalf("pane title %q is missing:\n%s", name, screen(m))
		}
		rows[name], cols[name] = r, lytCol(lines[r], "┌"+sub)
	}
	return lines, rows, cols
}

// lytWideModel is the seeded dashboard at width x height.
func lytWideModel(t *testing.T, width, height int) *Model {
	t.Helper()
	m := dashModel(t, dashOptions(t, seed(t)), width)
	m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	return m
}

func TestDashboardLayoutWidePanesStackedAtFullWidth(t *testing.T) {
	t.Parallel()
	for _, width := range []int{sideBySideWidth, 160} {
		m := lytWideModel(t, width, 40)
		lines, rows, cols := lytTitles(t, m)
		// Line 0 is the header; the panes get 37 lines. Goals holds two goals and the key
		// hints (5 lines), Needs you one row (its 4-line minimum), output 8, Tasks the rest.
		for name, want := range map[string]int{"Goals": 1, "Tasks": 6, "Needs you": 26, "output": 30} {
			if rows[name] != want || cols[name] != 0 {
				t.Errorf("%s frame starts at line %d column %d, want line %d column 0:\n%s",
					name, rows[name], cols[name], want, screen(m))
			}
			// Tasks shares its row with Running now, right after it on the same line; the
			// two widths add up to the width.
			w := width
			if name == "Tasks" {
				rr, rc := fltFind(t, lines, "┌ Running now")
				if rr != rows["Tasks"] || rc < 1 || rc >= width {
					t.Errorf("Running now starts at line %d column %d, want line %d and a column in 1..%d:\n%s",
						rr, rc, rows["Tasks"], width-1, screen(m))
				}
				w = rc
			}
			if l := []rune(lines[rows[name]]); len(l) < w || l[w-1] != '┐' {
				t.Errorf("%s frame is not %d columns wide: %q", name, w, string(l))
			}
		}
		if status := lytStatusRow(lines); status != len(lines)-1 || status != rows["output"]+8 {
			t.Errorf("status line is on line %d, want the last line %d right below output:\n%s",
				status, len(lines)-1, screen(m))
		}
		if strings.Contains(screen(m), "── output") {
			t.Errorf("the dashboard has an output title line:\n%s", screen(m))
		}
	}
}

func TestDashboardLayoutWideHeights(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		goalsRows, needsRows, height, goals, tasks, needs, output int
	}{
		{3, 1, 37, 5, 20, 4, 8},   // Goals fits its rows, Needs you at its minimum
		{1, 1, 37, 4, 21, 4, 8},   // Goals keeps 4 lines
		{30, 20, 37, 9, 9, 11, 8}, // long lists stop at 25% and 30% and scroll
		{30, 20, 30, 7, 6, 9, 8},  // Tasks just keeps 6 lines
		{30, 20, 27, 6, 6, 8, 7},  // too short: output gives way first
		{30, 20, 20, 5, 6, 5, 4},  // output at 4 lines, then Needs you gives way
		{30, 20, 18, 4, 6, 4, 4},  // every pane at its minimum
		{30, 20, 15, 4, 6, 4, 1},  // below the minimums: output first again
		{30, 20, 11, 3, 6, 1, 1},  // then Needs you, then Goals
		{5, 5, 4, 1, 1, 1, 1},     // never below 1 line
	} {
		goals, tasks, need, output := wideHeights(c.goalsRows, c.needsRows, c.height)
		if goals != c.goals || tasks != c.tasks || need != c.needs || output != c.output {
			t.Errorf("wideHeights(%d, %d, %d) = %d, %d, %d, %d, want %d, %d, %d, %d",
				c.goalsRows, c.needsRows, c.height, goals, tasks, need, output, c.goals, c.tasks, c.needs, c.output)
		}
	}
}

func TestDashboardLayoutWideFrameFocusStyles(t *testing.T) {
	t.Parallel()
	st := frameStyles{
		focus: lipgloss.NewStyle().SetString("F:"),
		blur:  lipgloss.NewStyle().SetString("B:"),
	}
	body := func(w, h int) string { return strings.Repeat("x", 30) } // wide enough for each title
	panes := []pane{{title: "Goals", body: body}, {title: "Tasks", body: body}, {title: "Needs you", body: body}, {title: "Running now", body: body}}
	for focus, name := range []string{"Goals", "Tasks", "Needs you", "Running now"} {
		out := layoutWide(panes, body, nil, 1, focus, 120, 37, st)
		for _, want := range []string{"F: ┌ " + name + " ", "B: ┌ output "} {
			if !strings.Contains(out, want) {
				t.Errorf("focus %s: no %q in\n%s", name, want, out)
			}
		}
		for _, other := range []string{"Goals", "Tasks", "Needs you", "Running now"} {
			if other != name && !strings.Contains(out, "B: ┌ "+other+" ") {
				t.Errorf("focus %s: %s is not blurred in\n%s", name, other, out)
			}
		}
	}
}

func TestDashboardLayoutStackedAtWidth100(t *testing.T) {
	t.Parallel()
	m := lytWideModel(t, 100, 30)
	lines, rows, cols := lytTitles(t, m)
	// Line 0 is the header; the panes get 27 lines. Output takes a quarter (6), Goals and
	// Needs you a quarter of the other 21 each (5), Tasks the remaining 11.
	wantRows := map[string]int{"Goals": 1, "Tasks": 6, "Needs you": 17, "output": 22}
	for name, want := range wantRows {
		if rows[name] != want || cols[name] != 0 {
			t.Errorf("%s frame starts at line %d column %d, want line %d column 0:\n%s",
				name, rows[name], cols[name], want, screen(m))
		}
		if l := []rune(lines[rows[name]]); len(l) != 100 || l[99] != '┐' {
			t.Errorf("%s frame is not 100 columns wide: %q", name, string(l))
		}
	}
	if status := lytStatusRow(lines); status != len(lines)-1 || status != 28 {
		t.Errorf("status line is on line %d of %d, want the last line right below output:\n%s",
			status, len(lines), screen(m))
	}
	if strings.Contains(screen(m), "── output") {
		t.Errorf("the dashboard has an output title line:\n%s", screen(m))
	}
}

func TestDashboardLayoutStackedHelpAndOverlayKeepOutput(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"?", "w"} {
		m := lytWideModel(t, 100, 30)
		press(m, key)
		lines := dashLines(m)
		out, status := lytRow(lines, "── output"), lytStatusRow(lines)
		// The output panel is its title line and a quarter of the height (7 lines), above
		// the status line.
		if out < 1 || status != len(lines)-1 || status < out+2 {
			t.Errorf("after %s the output panel and status line are not at the bottom:\n%s", key, screen(m))
		}
		if strings.Contains(screen(m), "┌ Goals ") {
			t.Errorf("after %s the dashboard panes are still shown:\n%s", key, screen(m))
		}
	}
}
