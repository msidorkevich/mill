package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// gcsRawRow returns the first line of raw (with colours) whose plain text contains sub, or "".
func gcsRawRow(raw, sub string) string {
	for _, l := range strings.Split(raw, "\n") {
		if strings.Contains(ansiRE.ReplaceAllString(l, ""), sub) {
			return l
		}
	}
	return ""
}

func TestCIStatusRowsDrawnInColour(t *testing.T) {
	t.Parallel()
	s := seed(t)
	storetest.SetStatus(t, s, "g1/b", store.TaskPublished)
	storetest.SetStatus(t, s, "g1/b", store.TaskCIGreen)
	storetest.SetStatus(t, s, "g1/c", store.TaskPublished)
	storetest.SetStatus(t, s, "g1/c", store.TaskCIRed)
	m := dashModel(t, dashOptions(t, s), 160)
	press(m, "down") // g1
	raw := m.View()
	green := gcsRawRow(raw, "◆ b")
	if !strings.Contains(green, "ci-green") {
		t.Fatalf("no ci-green row for b:\n%s", screen(m))
	}
	if !strings.Contains(green, "\x1b[32m◆\x1b[0m") || !strings.Contains(green, "\x1b[32mci-green\x1b[0m") {
		t.Errorf("ci-green row not drawn in green: %q", green)
	}
	red := gcsRawRow(raw, "◆ c")
	if !strings.Contains(red, "ci-red") {
		t.Fatalf("no ci-red row for c:\n%s", screen(m))
	}
	if !strings.Contains(red, "\x1b[31m◆\x1b[0m") || !strings.Contains(red, "\x1b[31mci-red\x1b[0m") {
		t.Errorf("ci-red row not drawn in red: %q", red)
	}
}

func TestCIStatusRowsShowPRNumber(t *testing.T) {
	t.Parallel()
	for status, want := range map[string]string{
		store.TaskPublished: "published #2",
		store.TaskCIGreen:   "ci-green #2",
		store.TaskCIRed:     "ci-red #2",
		store.TaskMergeable: "\x1b[32;1mmergeable #2\x1b[0m",
	} {
		t.Run(status, func(t *testing.T) {
			s := movStore(t)
			if status != store.TaskPublished {
				storetest.SetStatus(t, s, "g1/b", status)
			}
			// A later publish hook run records the URL again.
			if err := s.RecordHookRun(context.Background(), "g1", "g1/b", store.HookRunData{Event: "publish", OutputTail: "https://example.test/pr/2\n"}); err != nil {
				t.Fatal(err)
			}
			m := movModel(t, s, nil)
			movSelectGoal(t, m, "g1")
			row := gcsRawRow(m.View(), "◈ b")
			if status != store.TaskMergeable {
				row = ansiRE.ReplaceAllString(gcsRawRow(m.View(), " b  "+status), "")
			} else if !strings.Contains(row, "\x1b[32;1m◈\x1b[0m") {
				t.Errorf("mergeable row lacks a bold green ◈: %q", row)
			}
			if !strings.Contains(row, want) {
				t.Errorf("row of b = %q, want %q", row, want)
			}
		})
	}
}
