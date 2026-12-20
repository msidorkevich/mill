package tui

import (
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

const tunWhat = "the API or origin cannot be reached since 2026-01-02T03:04:05Z: no agent starts or publishes until it can (dial tcp: no route)"

func TestUnreachableLineShowsTextInStatusLineBeforeBattery(t *testing.T) {
	t.Parallel()
	for name, items := range map[string][]needs.Item{
		"alone":        {{Kind: needs.KindUnreachable, What: tunWhat, Info: true}},
		"with battery": {tbatItem(), {Kind: needs.KindUnreachable, What: tunWhat, Info: true}},
	} {
		m := tbatModel(t, items)
		lines := dashLines(m)
		if n := len(lines); n < 2 || lines[n-1] != "? help  q quit" {
			t.Fatalf("%s: the help line is not last:\n%s", name, screen(m))
		}
		if got := lines[len(lines)-2]; got != tunWhat {
			t.Errorf("%s: the status line is %q, want %q", name, got, tunWhat)
		}
	}
}
