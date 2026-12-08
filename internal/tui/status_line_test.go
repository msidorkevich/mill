package tui

import (
	"strings"
	"testing"
)

// TestStatusWithLineBreaksKeepsTheFrameHeight draws a status or a notice with line breaks and
// checks that it takes one line: the frame keeps the terminal's height and the status line
// holds the whole message.
func TestStatusWithLineBreaksKeepsTheFrameHeight(t *testing.T) {
	t.Parallel()
	const (
		message = "git push failed:\nfatal: could not read Username\nhint: set a token\n"
		folded  = "git push failed: fatal: could not read Username hint: set a token"
	)
	// The help overlay does not fill the terminal (its output panel draws fewer rows than it
	// reserves), so for it the test only asserts that the frame never grows past the height.
	for _, tc := range []struct {
		name   string
		set    func(m *Model)
		status string
		fills  bool
	}{
		{"status", func(m *Model) { m.status = message }, "✗ " + folded, true},
		{"notice", func(m *Model) { m.notice = message }, folded, true},
		{"help overlay status", func(m *Model) { m.help = true; m.status = message }, "✗ " + folded, false},
		{"help overlay notice", func(m *Model) { m.help = true; m.notice = message }, folded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			m, _ := fltModel(t, seed(t), 160, 40)
			tc.set(m)
			lines := dashLines(m)
			if n := len(lines); n > 40 || (tc.fills && n != 40) {
				t.Fatalf("the screen has %d lines, want 40:\n%s", n, screen(m))
			}
			if last := lines[len(lines)-1]; last != "? help  q quit" {
				t.Errorf("the last line is %q, want %q", last, "? help  q quit")
			}
			if got := lines[len(lines)-2]; got != tc.status {
				t.Errorf("the status line is %q, want %q", got, tc.status)
			}
			if n := strings.Count(screen(m), "? help  q quit"); n != 1 {
				t.Errorf("the help line is on the screen %d times, want once:\n%s", n, screen(m))
			}
		})
	}
}
