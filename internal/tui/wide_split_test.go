package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
)

// wspPanes are panes whose Tasks and Running now bodies are the given lines.
func wspPanes(tasks, running []string) []pane {
	one := func(w, h int) string { return "x" }
	lines := func(l []string) func(w, h int) string {
		return func(w, h int) string { return strings.Join(l, "\n") }
	}
	return []pane{{title: "Goals", body: one}, {title: "Tasks", body: lines(tasks)}, {title: "Needs you", body: one}, {title: "Running now", body: lines(running)}}
}

// wspLines draws layoutWide at width x 40 and returns its lines.
func wspLines(tasks, running []string, width int) []string {
	panes := wspPanes(tasks, running)
	return strings.Split(layoutWide(panes, panes[0].body, nil, 1, paneGoals, width, 40, frameStyles{}), "\n")
}

// wspWidths is the widths of the Tasks and Running now frames, read from the line of the
// Tasks top border.
func wspWidths(t *testing.T, lines []string) (tasksW, runningW int) {
	t.Helper()
	row, _ := fltFind(t, lines, "┌ Tasks ")
	_, rc, rw, _ := rpnFrame(t, lines, "Running now")
	if lipgloss.Width(lines[row]) != rc+rw {
		t.Fatalf("line %d is %d cells, want Running now to end it at %d: %q", row, lipgloss.Width(lines[row]), rc+rw, lines[row])
	}
	return rc, rw
}

func wspRows(n, cells int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = strings.Repeat("t", cells)
	}
	return out
}

func TestWideSplitGivesLongRunningRowRoom(t *testing.T) {
	t.Parallel()
	const width = 160
	long := "agent g1/some-task " + strings.Repeat("w", 51) // 70 cells
	lines := wspLines(wspRows(3, 20), []string{long}, width)
	_, rw := wspWidths(t, lines)
	if rw <= width/3 {
		t.Errorf("Running now is %d wide, want more than %d", rw, width/3)
	}
	if !strings.Contains(strings.Join(lines, "\n"), long) {
		t.Errorf("the Running now row is cut:\n%s", strings.Join(lines, "\n"))
	}
}

func TestWideSplitEmptyRunningGivesTasksMost(t *testing.T) {
	t.Parallel()
	const width = 160
	lines := wspLines(wspRows(3, 300), nil, width)
	tw, rw := wspWidths(t, lines)
	if tw < width-wideSplitMin || rw > wideSplitMin {
		t.Errorf("Tasks is %d wide and Running now %d, want Tasks at least %d and Running now at most %d", tw, rw, width-wideSplitMin, wideSplitMin)
	}
}

func TestWideSplitBothLongKeepMinimum(t *testing.T) {
	t.Parallel()
	for _, width := range []int{120, 200} {
		lines := wspLines(wspRows(3, 300), wspRows(3, 400), width)
		tw, rw := wspWidths(t, lines)
		if tw < wideSplitMin || rw < wideSplitMin || tw+rw != width {
			t.Errorf("width %d: Tasks %d and Running now %d wide, want both at least %d adding up to %d", width, tw, rw, wideSplitMin, width)
		}
		for i, l := range lines {
			if lipgloss.Width(l) != width {
				t.Errorf("width %d: line %d is %d cells", width, i, lipgloss.Width(l))
			}
		}
	}
}

func TestWideSplitStableForSmallChanges(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ tasks, running, width int }{
		{50, 40, 160}, {101, 61, 160}, {300, 400, 120}, {20, 70, 200}, {200, 3, 160},
	} {
		want := wideSplit(c.tasks, c.running, c.width)
		// The values 4k-3..4k share one bucket; check every one of them in each pane.
		bt, br := (c.tasks+3)/4*4, (c.running+3)/4*4
		for dt := 0; dt < 4; dt++ {
			for dr := 0; dr < 4; dr++ {
				if got := wideSplit(bt-dt, br-dr, c.width); got != want {
					t.Errorf("wideSplit(%d, %d, %d) = %d, want %d as for (%d, %d)", bt-dt, br-dr, c.width, got, want, c.tasks, c.running)
				}
			}
		}
		// Growing by one column and back gives the original split.
		_ = wideSplit(c.tasks+1, c.running, c.width)
		if got := wideSplit(c.tasks, c.running, c.width); got != want {
			t.Errorf("wideSplit(%d, %d, %d) = %d after a change, want %d", c.tasks, c.running, c.width, got, want)
		}
		if want < 1 || want >= c.width {
			t.Errorf("wideSplit(%d, %d, %d) = %d, want 1..%d", c.tasks, c.running, c.width, want, c.width-1)
		}
	}
}

func TestWideSplitStackedLayoutUnchanged(t *testing.T) {
	t.Parallel()
	const width, height = 100, 40
	panes := wspPanes(wspRows(3, 20), wspRows(1, 20))
	lines := strings.Split(layout(panes, panes[0].body, paneGoals, width, height, frameStyles{}), "\n")
	_, share, _, _ := stackedHeights(height)
	wantT, wantR := stackedRunning(share)
	tr, tc, tw, th := rpnFrame(t, lines, "Tasks")
	rr, rc, rw, rh := rpnFrame(t, lines, "Running now")
	if tc != 0 || rc != 0 || tw != width || rw != width || rr != tr+th || th != wantT || rh != wantR {
		t.Errorf("Tasks at line %d (%dx%d), Running now at line %d column %d (%dx%d); want full width, stacked, %d and %d lines",
			tr, tw, th, rr, rc, rw, rh, wantT, wantR)
	}
}
