package tui

import (
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"
)

// frmPlainStyles renders frames without colour codes, as on a non-terminal output.
func frmPlainStyles() frameStyles {
	return newFrameStyles(lipgloss.NewRenderer(io.Discard))
}

// frmANSIStyles renders frames with ANSI colour and attribute codes.
func frmANSIStyles() frameStyles {
	r := lipgloss.NewRenderer(io.Discard)
	r.SetColorProfile(termenv.ANSI256)
	return newFrameStyles(r)
}

// frmBody returns a body that ignores its size and always renders text.
func frmBody(text string) func(w, h int) string {
	return func(w, h int) string { return text }
}

// frmSGR is the parameter list of the SGR sequence that directly precedes the rune ch in s, or
// "" when there is none.
func frmSGR(s, ch string) string {
	m := regexp.MustCompile(`\x1b\[([0-9;]*)m` + regexp.QuoteMeta(ch)).FindStringSubmatch(s)
	if m == nil {
		return ""
	}
	return m[1]
}

// frmHasParam reports whether the SGR parameter list params contains the code param.
func frmHasParam(params, param string) bool {
	for _, p := range strings.Split(params, ";") {
		if p == param {
			return true
		}
	}
	return false
}

func TestFrameHasExactSize(t *testing.T) {
	st := frmPlainStyles()
	for _, sz := range [][2]int{{4, 2}, {10, 5}, {30, 8}, {7, 3}} {
		w, h := sz[0], sz[1]
		lines := frameBox("goals", frmBody("x"), w, h, false, st)
		if len(lines) != h {
			t.Fatalf("frameBox %dx%d: got %d lines, want %d", w, h, len(lines), h)
		}
		for i, l := range lines {
			if got := lipgloss.Width(l); got != w {
				t.Errorf("frameBox %dx%d: line %d is %d cells wide, want %d: %q", w, h, i, got, w, l)
			}
		}
	}
}

func TestFrameCornersAndBordersAtEdges(t *testing.T) {
	st := frmPlainStyles()
	w, h := 12, 4
	lines := frameBox("logs", frmBody(""), w, h, true, st)

	if want := "┌ logs "; !strings.HasPrefix(lines[0], want) {
		t.Errorf("top line %q does not start with %q", lines[0], want)
	}
	if !strings.HasSuffix(lines[0], "┐") {
		t.Errorf("top line %q does not end with ┐", lines[0])
	}
	if want := "└" + strings.Repeat("─", w-2) + "┘"; lines[h-1] != want {
		t.Errorf("bottom line = %q, want %q", lines[h-1], want)
	}
	for i := 1; i < h-1; i++ {
		if !strings.HasPrefix(lines[i], "│") || !strings.HasSuffix(lines[i], "│") {
			t.Errorf("line %d = %q, want │ at both edges", i, lines[i])
		}
	}
}

func TestFrameTitleInsideTopBorder(t *testing.T) {
	lines := frameBox("goals", frmBody(""), 20, 4, false, frmPlainStyles())
	if want := "┌ goals "; !strings.HasPrefix(lines[0], want) {
		t.Errorf("top line = %q, want the title after %q", lines[0], want)
	}
	if strings.Contains(lines[1], "goals") {
		t.Errorf("title leaked into the body row: %q", lines[1])
	}
}

func TestFrameBodyReceivesInnerSize(t *testing.T) {
	var gotW, gotH int
	body := func(w, h int) string {
		gotW, gotH = w, h
		return ""
	}
	frameBox("t", body, 10, 5, false, frmPlainStyles())
	if gotW != 8 || gotH != 3 {
		t.Errorf("body got size %dx%d, want 8x3", gotW, gotH)
	}
}

func TestFrameBodyContentAtInnerCoordinates(t *testing.T) {
	lines := frameBox("t", frmBody("ab\ncd"), 10, 5, false, frmPlainStyles())
	blank := "│" + strings.Repeat(" ", 8) + "│"
	want := []string{
		"┌ t " + strings.Repeat("─", 5) + "┐",
		"│ab      │",
		"│cd      │",
		blank,
		"└" + strings.Repeat("─", 8) + "┘",
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Errorf("line %d = %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestFrameLongTitleIsTruncated(t *testing.T) {
	lines := frameBox("a very long title here", frmBody(""), 12, 4, false, frmPlainStyles())
	if got := lipgloss.Width(lines[0]); got != 12 {
		t.Errorf("top line is %d cells wide, want 12: %q", got, lines[0])
	}
	if want := "┌ a very… ─┐"; lines[0] != want {
		t.Errorf("top line = %q, want %q", lines[0], want)
	}
}

func TestFrameTinySizesDoNotPanic(t *testing.T) {
	st := frmPlainStyles()
	for w := -1; w <= 4; w++ {
		for h := -1; h <= 3; h++ {
			lines := frameBox("title", frmBody("body"), w, h, true, st)
			wantLines := h
			if h < 0 {
				wantLines = 0
			}
			if len(lines) != wantLines {
				t.Errorf("frameBox %dx%d: got %d lines, want %d", w, h, len(lines), wantLines)
			}
			for i, l := range lines {
				if got := lipgloss.Width(l); got > max(w, 0) {
					t.Errorf("frameBox %dx%d: line %d is %d cells wide, want at most %d: %q", w, h, i, got, max(w, 0), l)
				}
			}
		}
	}
}

func TestFrameFocusedBorderUsesBoldColour(t *testing.T) {
	lines := frameBox("t", frmBody(""), 10, 4, true, frmANSIStyles())
	params := frmSGR(lines[0], "┌")
	if !frmHasParam(params, "1") {
		t.Errorf("focused border SGR %q has no bold code", params)
	}
	if !frmHasParam(params, "36") {
		t.Errorf("focused border SGR %q has no accent colour code", params)
	}
}

func TestFrameUnfocusedBorderIsFaint(t *testing.T) {
	lines := frameBox("t", frmBody(""), 10, 4, false, frmANSIStyles())
	if params := frmSGR(lines[0], "┌"); !frmHasParam(params, "2") {
		t.Errorf("unfocused border SGR %q has no faint code", params)
	}
}

func TestFrameFocusChangesOutput(t *testing.T) {
	st := frmANSIStyles()
	focused := frameBox("t", frmBody("x"), 10, 4, true, st)
	blurred := frameBox("t", frmBody("x"), 10, 4, false, st)
	if strings.Join(focused, "\n") == strings.Join(blurred, "\n") {
		t.Error("focused and unfocused frames render identically")
	}
}
