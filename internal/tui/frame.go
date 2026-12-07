package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"
)

// frameStyles are the looks of a pane frame: focus for a focused pane's border and title, blur
// for the others.
type frameStyles struct {
	focus lipgloss.Style
	blur  lipgloss.Style
}

// newFrameStyles builds the frame looks from r, so the colours follow r's colour profile.
func newFrameStyles(r *lipgloss.Renderer) frameStyles {
	return frameStyles{
		focus: r.NewStyle().Bold(true).Foreground(lipgloss.Color("6")),
		blur:  r.NewStyle().Faint(true),
	}
}

// frameBox draws one pane as a box of exactly w x h cells. The title sits in the top border and
// body is rendered at the inner size (w-2) x (h-2). When the box is too small for a title and a
// body (w < 4 or h < 2) only the border is drawn, cut to fit: h lines, each at most w wide.
func frameBox(title string, body func(w, h int) string, w, h int, focused bool, st frameStyles) []string {
	if h <= 0 {
		return nil
	}
	if w <= 0 {
		return make([]string, h)
	}
	border := st.blur
	if focused {
		border = st.focus
	}
	if w < 4 || h < 2 {
		return frameBorderOnly(w, h, border)
	}

	lines := make([]string, 0, h)
	lines = append(lines, border.Render(frameTop(title, w)))

	inner := frameClipBody(body(w-2, h-2), w-2, h-2)
	side := border.Render("│")
	for _, l := range inner {
		lines = append(lines, side+l+side)
	}

	lines = append(lines, border.Render("└"+strings.Repeat("─", w-2)+"┘"))
	return lines
}

// frameTop is the top border of width w (w >= 4): '┌ ' + title + ' ' + dashes + '┐'. A title
// wider than the room left for it ends in an ellipsis.
func frameTop(title string, w int) string {
	room := w - 5
	if room < 0 {
		room = 0
	}
	t := frameFitTitle(title, room)
	fill := w - 4 - lipgloss.Width(t)
	return "┌ " + t + " " + strings.Repeat("─", fill) + "┐"
}

// frameFitTitle returns title cut to at most width cells, ending in "…" when cut.
func frameFitTitle(title string, width int) string {
	if lipgloss.Width(title) <= width {
		return title
	}
	if width <= 0 {
		return ""
	}
	r := []rune(title)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > width {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

// frameClipBody renders body into exactly h lines of exactly w cells each.
func frameClipBody(s string, w, h int) []string {
	if h <= 0 {
		return nil
	}
	lines := strings.Split(clip(s, w, h), "\n")
	for i, l := range lines {
		if pad := w - lipgloss.Width(l); pad > 0 {
			lines[i] = l + strings.Repeat(" ", pad)
		}
	}
	for len(lines) < h {
		lines = append(lines, strings.Repeat(" ", w))
	}
	return lines
}

// frameBorderOnly draws h lines of a w-wide border for boxes too small to hold a title or body.
// Width 1 keeps the edge characters only.
func frameBorderOnly(w, h int, border lipgloss.Style) []string {
	top, mid, bot := frameEdges(w)
	lines := make([]string, h)
	for i := range lines {
		switch {
		case i == 0:
			lines[i] = border.Render(top)
		case i == h-1:
			lines[i] = border.Render(bot)
		default:
			lines[i] = border.Render(mid)
		}
	}
	return lines
}

// frameEdges returns the top, middle and bottom rows of a w-wide box without a body.
func frameEdges(w int) (top, mid, bot string) {
	switch {
	case w == 1:
		return "┌", "│", "└"
	case w == 2:
		return "┌┐", "││", "└┘"
	default:
		d := strings.Repeat("─", w-2)
		return "┌" + d + "┐", "│" + strings.Repeat(" ", w-2) + "│", "└" + d + "┘"
	}
}
