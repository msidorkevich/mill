package tui

import (
	"context"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
)

// tbatWhat is the text of the battery item the fake Needs returns.
const tbatWhat = "battery at 15% is below battery_min_level 20: no agent or gate starts"

// tbatItem is the battery needs item: an informational item, with its lift as its command.
func tbatItem() needs.Item {
	return needs.Item{Kind: needs.KindBattery, What: tbatWhat, Command: "plug in, or set battery_mode = false in the config", Info: true}
}

// tbatModel renders the dashboard over a seeded store at 240 x 50 with items as Needs.
func tbatModel(t *testing.T, items []needs.Item) *Model {
	t.Helper()
	opts := dashOptions(t, seed(t))
	opts.Needs = func(context.Context) ([]needs.Item, error) { return items, nil }
	return dashModel(t, opts, 240)
}

func TestBatteryLineShowsBatteryStateInStatusLine(t *testing.T) {
	t.Parallel()
	m := tbatModel(t, []needs.Item{tbatItem()})
	lines := dashLines(m)
	if n := len(lines); n < 2 || lines[n-1] != "? help  q quit" {
		t.Fatalf("the help line is not last:\n%s", screen(m))
	}
	if got := lines[len(lines)-2]; got != tbatWhat {
		t.Errorf("the status line is %q, want %q:\n%s", got, tbatWhat, screen(m))
	}
}

func TestBatteryLineIsListedInNeedsPane(t *testing.T) {
	t.Parallel()
	m := tbatModel(t, []needs.Item{tbatItem()})
	lines := dashLines(m)
	if dashLineWith(lines, "Needs you (1)") < 0 {
		t.Errorf("the Needs you pane does not count the battery item:\n%s", screen(m))
	}
	if dashLineWith(lines, "battery — "+tbatWhat) < 0 {
		t.Errorf("the Needs you pane lacks the battery item:\n%s", screen(m))
	}
}

func TestBatteryLineIsAbsentWithoutBatteryItem(t *testing.T) {
	t.Parallel()
	m := tbatModel(t, nil)
	if strings.Contains(screen(m), "battery") {
		t.Errorf("battery text is shown without a battery item:\n%s", screen(m))
	}
}

func TestBatteryLineYieldsToStatusMessage(t *testing.T) {
	t.Parallel()
	opts := dashOptions(t, seed(t))
	opts.Needs = func(context.Context) ([]needs.Item, error) { return []needs.Item{tbatItem()}, nil }
	m := dashModel(t, opts, 240)
	m.status = "git push failed"
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50}) // redraws the frame with the status
	if lines := dashLines(m); lines[len(lines)-2] != "✗ git push failed" {
		t.Errorf("the status line is %q, want the status message:\n%s", lines[len(lines)-2], screen(m))
	}
}
