package tui

import (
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
