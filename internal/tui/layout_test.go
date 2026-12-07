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

func TestDashboardLayoutWideTasksFullWidthBelowTopRow(t *testing.T) {
	t.Parallel()
	m := lytWideModel(t, 160, 40)
	lines, rows, cols := lytTitles(t, m)
	// Line 0 is the header; the panes get 37 lines (the terminal height minus 3). The top row
	// is 30% of that (11 lines), so Tasks starts on line 1+11. Needs you holds one row
	// ("nothing needs you"), so it gets its 4-line minimum and ends just above the status line.
	gw := m.goals.rowWidth(goalTitleMax) + 2
	wantRows := map[string]int{"Goals": 1, "output": 1, "Tasks": 12, "Needs you": 34}
	wantCols := map[string]int{"Goals": 0, "output": gw, "Tasks": 0, "Needs you": 0}
	for name := range wantRows {
		if rows[name] != wantRows[name] || cols[name] != wantCols[name] {
			t.Errorf("%s frame starts at line %d column %d, want line %d column %d:\n%s",
				name, rows[name], cols[name], wantRows[name], wantCols[name], screen(m))
		}
	}
	// The frames sit side by side: Goals' right corner, then output's left one.
	if !strings.HasPrefix(string([]rune(lines[1])[gw-1:]), "┐┌ output ") {
		t.Errorf("output does not start right after the Goals frame (width %d):\n%s", gw, screen(m))
	}
	// Tasks and Needs you span the full width: their top borders end in the last column.
	for _, name := range []string{"Tasks", "Needs you"} {
		l := []rune(lines[rows[name]])
		if len(l) != 160 || l[159] != '┐' {
			t.Errorf("%s frame is not 160 columns wide: %q", name, string(l))
		}
	}
	status := lytStatusRow(lines)
	if status != len(lines)-1 || status != rows["Needs you"]+4 {
		t.Errorf("status line is on line %d, want the last line %d right below Needs you:\n%s",
			status, len(lines)-1, screen(m))
	}
	if h := rows["Needs you"] - rows["Tasks"]; h < 6 {
		t.Errorf("Tasks frame is %d lines, want at least 6", h)
	}
	for i, l := range lines {
		if strings.Contains(l, paneSepText) || strings.Contains(l, "── output") {
			t.Errorf("line %d has a pane separator or an output title line: %q", i, l)
		}
	}
}

// paneSepText is the separator side-by-side panes had before they were framed.
const paneSepText = " │ "

func TestDashboardLayoutWideGoalsShrinksTitleForOutput(t *testing.T) {
	t.Parallel()
	// Goal rows are 60 columns plus their title, capped at titleMax.
	var caps []int
	rowWidth := func(titleMax int) int { caps = append(caps, titleMax); return 60 + titleMax }
	body := func(w, h int) string { return "" }
	panes := []pane{{title: "Goals", body: body}, {title: "Tasks", body: body}, {title: "Needs you", body: body}}
	for _, c := range []struct{ width, goals, titleMax int }{
		{160, 60 + goalTitleMax + 2, goalTitleMax}, // output keeps 58 columns: Goals at full width
		{132, 102, goalTitleMax},                   // output keeps exactly 30 columns
		{120, 90, goalTitleMax - 12},               // output would get 18: titles give 12 columns
	} {
		caps = nil
		lines := strings.Split(layoutWide(panes, body, rowWidth, 1, paneGoals, c.width, 37, frameStyles{}), "\n")
		if got := lytCol(lines[0], "┌ output "); got != c.goals {
			t.Errorf("width %d: output starts at column %d, want %d after the Goals frame:\n%s", c.width, got, c.goals, lines[0])
		}
		if last := caps[len(caps)-1]; last != c.titleMax {
			t.Errorf("width %d: Goals titles capped at %d, want %d", c.width, last, c.titleMax)
		}
		if w := len([]rune(lines[0])); w != c.width {
			t.Errorf("width %d: the top row is %d columns wide", c.width, w)
		}
	}
}

func TestDashboardLayoutWideHeights(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		needsRows, height, top, tasks, needs int
	}{
		{1, 37, 11, 22, 4},   // 30% top row, Needs you at its minimum
		{20, 37, 11, 15, 11}, // a long Needs you list stops at 30% and scrolls
		{1, 20, 8, 8, 4},     // the top row keeps 8 lines
		{1, 16, 6, 6, 4},     // too short: the top row gives way first
		{5, 10, 1, 6, 3},     // then Needs you
		{5, 4, 1, 2, 1},      // never below 1 line
	} {
		top, tasks, need := wideHeights(c.needsRows, c.height)
		if top != c.top || tasks != c.tasks || need != c.needs {
			t.Errorf("wideHeights(%d, %d) = %d, %d, %d, want %d, %d, %d",
				c.needsRows, c.height, top, tasks, need, c.top, c.tasks, c.needs)
		}
	}
}

func TestDashboardLayoutWideFrameFocusStyles(t *testing.T) {
	t.Parallel()
	st := frameStyles{
		focus: lipgloss.NewStyle().SetString("F:"),
		blur:  lipgloss.NewStyle().SetString("B:"),
	}
	body := func(w, h int) string { return "x" }
	panes := []pane{{title: "Goals", body: body}, {title: "Tasks", body: body}, {title: "Needs you", body: body}}
	for focus, name := range []string{"Goals", "Tasks", "Needs you"} {
		out := layoutWide(panes, body, func(int) int { return 20 }, 1, focus, 120, 37, st)
		for _, want := range []string{"F: ┌ " + name + " ", "B: ┌ output "} {
			if !strings.Contains(out, want) {
				t.Errorf("focus %s: no %q in\n%s", name, want, out)
			}
		}
		for _, other := range []string{"Goals", "Tasks", "Needs you"} {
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
