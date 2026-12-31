package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// rpnFrame is where the frame whose top border starts with "┌ "+title starts (line, column in
// cells), how wide it is and how many lines it has. The test fails without it.
func rpnFrame(t *testing.T, lines []string, title string) (row, col, width, height int) {
	t.Helper()
	row, col = fltFind(t, lines, "┌ "+title)
	top := []rune(ansiRE.ReplaceAllString(lines[row], ""))
	right := -1
	for i := col; i < len(top); i++ {
		if top[i] == '┐' {
			right = i
			break
		}
	}
	if right < 0 {
		t.Fatalf("the %s frame has no top right corner: %q", title, lines[row])
	}
	for i := row + 1; i < len(lines); i++ {
		if l := []rune(lines[i]); col < len(l) && l[col] == '└' {
			return row, col, right - col + 1, i - row + 1
		}
	}
	t.Fatalf("the %s frame has no bottom border:\n%s", title, strings.Join(lines, "\n"))
	return 0, 0, 0, 0
}

func TestRunningLayoutWideBesideTasks(t *testing.T) {
	t.Parallel()
	for _, width := range []int{sideBySideWidth, 160, 200} {
		opts := dashOptions(t, seed(t))
		opts.Running = (&rpnSource{rows: rpnRows()}).read
		m, _ := rpnFrameModel(t, opts, width, 40)
		lines := dashLines(m)
		fltCheckFrameLines(t, lines, width)
		tr, tc, tw, th := rpnFrame(t, lines, "Tasks ")
		rr, rc, rw, rh := rpnFrame(t, lines, "Running now (3) ")
		if tc != 0 || tw < 1 || tw >= width {
			t.Errorf("width %d: Tasks starts at column %d and is %d wide, want column 0 and a width below %d:\n%s",
				width, tc, tw, width, screen(m))
		}
		if rr != tr || rc != tw || rw != width-tw || rh != th {
			t.Errorf("width %d: Running now is at line %d column %d, %dx%d; want line %d column %d, %dx%d:\n%s",
				width, rr, rc, rw, rh, tr, tw, width-tw, th, screen(m))
		}
		_, wantTasks, _, _ := wideHeights(3, 1, 37) // two goals and the key hints; one Needs you row
		if th != wantTasks {
			t.Errorf("width %d: the Tasks row is %d lines, want the Tasks area of wideHeights (%d)", width, th, wantTasks)
		}
	}
}

func TestRunningLayoutStackedBelowTasks(t *testing.T) {
	t.Parallel()
	for _, height := range []int{30, 50} {
		opts := dashOptions(t, seed(t))
		opts.Running = (&rpnSource{rows: rpnRows()}).read
		m, _ := rpnFrameModel(t, opts, 100, height)
		lines := dashLines(m)
		fltCheckFrameLines(t, lines, 100)
		tr, _, tw, th := rpnFrame(t, lines, "Tasks ")
		rr, rc, rw, rh := rpnFrame(t, lines, "Running now (3) ")
		_, share, _, _ := stackedHeights(height - 3) // the header, status and free lines
		wantT, wantR := stackedRunning(share)
		if tw != 100 || rw != 100 || rc != 0 || rr != tr+th || th != wantT || rh != wantR || th+rh != share {
			t.Errorf("height %d: Tasks at line %d (%dx%d), Running now at line %d column %d (%dx%d); want Running now right below Tasks, full width, %d and %d lines of %d:\n%s",
				height, tr, tw, th, rr, rc, rw, rh, wantT, wantR, share, screen(m))
		}
	}
}

func TestRunningLayoutStackedTasksKeepsItsBorder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ share, tasks, running int }{
		{11, 8, 3}, // Running now a third, at least 3
		{30, 20, 10},
		{5, 2, 3},
		{4, 2, 2}, // Running now gives way; Tasks keeps its border
		{2, 2, 0},
	} {
		if tasks, running := stackedRunning(c.share); tasks != c.tasks || running != c.running {
			t.Errorf("stackedRunning(%d) = %d, %d, want %d, %d", c.share, tasks, running, c.tasks, c.running)
		}
	}
}

func TestRunningLayoutWideFrameWidthsAddUp(t *testing.T) {
	t.Parallel()
	st := frameStyles{}
	body := func(w, h int) string { return "x" }
	panes := []pane{{title: "Goals", body: body}, {title: "Tasks", body: body}, {title: "Needs you", body: body}, {title: "Running now", body: body}}
	for _, width := range []int{sideBySideWidth, 121, 161} {
		for i, l := range strings.Split(layoutWide(panes, body, nil, 1, paneGoals, width, 37, st), "\n") {
			if lipgloss.Width(l) != width {
				t.Errorf("width %d: line %d is %d cells: %q", width, i, lipgloss.Width(l), l)
			}
		}
	}
}
