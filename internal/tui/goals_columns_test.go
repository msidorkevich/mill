package tui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// gcolView is a Goals pane over one goal with the given status, title and spend, one of its
// two tasks landed and a Needs-you item.
func gcolView(status, title string, spend float64) *goalsView {
	v := newGoalsView(nil, nil)
	// The status shown follows the live work: a blocked goal needs a blocked task and a running
	// one a live claim.
	second := store.Task{ID: "g1/b", Status: store.TaskPending}
	claims := map[string]store.TaskClaim{}
	switch status {
	case store.GoalBlocked:
		second.Status = store.TaskBlocked
	case store.GoalRunning:
		claims[second.ID] = store.TaskClaim{}
	}
	v.Update(snapshot{
		Goals: []store.Goal{{ID: "g1", Status: status, Title: title}},
		Tasks: map[string][]goalTask{"g1": {
			{Task: store.Task{ID: "g1/a", Status: store.TaskLanded}},
			{Task: second},
		}},
		Claims: claims,
		Spend:  map[string]float64{"g1": spend},
		Needs:  []needs.Item{{GoalID: "g1"}},
	})
	return v
}

// gcolRow is the goal row of the pane drawn at width.
func gcolRow(v *goalsView, width int) string {
	row, _, _ := strings.Cut(v.View(width, 10), "\n")
	return row
}

var gcolTitle = strings.Repeat("abcdefghij", 6)

const gcolFixed = "> g1    ● running  [████░░░░] 1/2    $1.50 ! "

func TestGoalRowCapsLongTitle(t *testing.T) {
	t.Parallel()
	v := gcolView(store.GoalRunning, gcolTitle, 1.5)
	for _, width := range []int{0, 200} {
		if got, want := gcolRow(v, width), gcolFixed+gcolTitle[:39]+"…"; got != want {
			t.Errorf("width %d: row = %q, want %q", width, got, want)
		}
	}
}

func TestGoalRowShrinksTitleFirst(t *testing.T) {
	t.Parallel()
	v := gcolView(store.GoalRunning, gcolTitle, 1.5)
	width := v.rowWidth(goalTitleMax) - 30
	if got, want := gcolRow(v, width), gcolFixed+gcolTitle[:9]+"…"; got != want {
		t.Errorf("row = %q, want %q", got, want)
	}
	if got := gcolRow(v, lipgloss.Width(gcolFixed)); got != gcolFixed {
		t.Errorf("row without room for a title = %q, want %q", got, gcolFixed)
	}
}

func TestGoalRowWidthStableAcrossStatusAndSpend(t *testing.T) {
	t.Parallel()
	want := lipgloss.Width(gcolFixed) + goalTitleMax
	for _, status := range store.GoalStatuses {
		for _, spend := range []float64{0, 1.5, 9999.99} {
			if got := gcolView(status, gcolTitle, spend).rowWidth(goalTitleMax); got != want {
				t.Errorf("%s $%.2f: rowWidth = %d, want %d", status, spend, got, want)
			}
		}
	}
	if got := gcolView(store.GoalDone, gcolTitle, 12345.67).rowWidth(goalTitleMax); got != want+1 {
		t.Errorf("a wider spend: rowWidth = %d, want %d", got, want+1)
	}
}

func TestGoalRowStatusMarkAndColour(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]struct{ cell, color string }{
		store.GoalDraft:    {"○ draft", "90"},
		store.GoalApproved: {"○ approved", "90"},
		store.GoalRunning:  {"● running", "33"},
		store.GoalDone:     {"◆ done", "34"},
		store.GoalBlocked:  {"✖ blocked", "31"},
		store.GoalLanded:   {"✔ landed", "32"},
	} {
		v := gcolView(status, "title", 0)
		if got := gcolRow(v, 0); !strings.Contains(got, want.cell) || strings.Contains(got, "\x1b") {
			t.Errorf("%s without colour: row = %q, want plain %q", status, got, want.cell)
		}
		v.color = true
		if got, cell := gcolRow(v, 0), "\x1b["+want.color+"m"+want.cell+"\x1b[0m"; !strings.Contains(got, cell) {
			t.Errorf("%s: row = %q, want it to contain %q", status, got, cell)
		}
	}
}

func TestGoalColoursFollowNoColor(t *testing.T) {
	t.Parallel()
	for noColor, want := range map[string]bool{"": true, "1": false} {
		opts := dashOptions(t, seed(t))
		opts.Getenv = func(name string) string {
			if name == "NO_COLOR" {
				return noColor
			}
			return ""
		}
		view := dashModel(t, opts, 240).View()
		if got := strings.Contains(view, "\x1b[90m○ draft\x1b[0m"); got != want {
			t.Errorf("NO_COLOR=%q: coloured goal status = %v, want %v", noColor, got, want)
		}
	}
}
