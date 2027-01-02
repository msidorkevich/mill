package graph

import (
	"io"
	"os"
	"strings"
	"unicode/utf8"
)

// colors maps a status to its SGR colour code.
var colors = map[string]string{
	"landed":    "32",
	"mergeable": "32;1",
	"ci-green":  "32",
	"ci-red":    "31",
	"published": "34",
	"verified":  "34",
	"running":   "33",
	"pending":   "90",
	"blocked":   "31",
	"failed":    "31",
	"dropped":   "2",
}

// phaseStyles gives each phase of a running task its own mark and SGR colour, so phases
// differ without colour too. A phase not listed keeps the running mark and colour.
var phaseStyles = map[string]struct{ mark, color string }{
	"implement":        {"●", "33"},
	"implementing":     {"●", "33"},
	"gate":             {"◐", "36"},
	"waiting for gate": {"◐", "36"},
	"waiting for load": {"◔", "36"},
	"verify":           {"◑", "35"},
	"merge-check":      {"⧉", "35;1"},
	"verifying":        {"◑", "35"},
	"fixing":           {"✎", "33;1"},
	"restack":          {"↻", "34"},
	"restacking":       {"↻", "34"},
}

// prStatuses are the statuses whose status column shows the PR number after the status word.
var prStatuses = map[string]bool{"published": true, "ci-green": true, "ci-red": true, "mergeable": true}

// rowStyle returns the mark, status column text and SGR colour ("" for none) of r: a
// running row with a phase shows "running (<phase>)" in the phase's mark and colour, and a
// published, ci-green, ci-red or mergeable row with a PR shows "<status> #<PR>".
func rowStyle(r Row) (mark, text, color string) {
	mark, text, color = Mark(r.Status), r.Status, colors[r.Status]
	if r.Status == "running" && r.Phase != "" {
		text = "running (" + r.Phase + ")"
		if st, ok := phaseStyles[r.Phase]; ok {
			mark, color = st.mark, st.color
		}
	}
	if r.PR != "" && prStatuses[r.Status] {
		text += " #" + r.PR
	}
	return mark, text, color
}

// sgr wraps s in the SGR colour code c when color is set and c is not empty.
func sgr(s, c string, color bool) string {
	if !color || c == "" {
		return s
	}
	return "\x1b[" + c + "m" + s + "\x1b[0m"
}

// paint wraps s in the colour of status when color is set and the status has one.
func paint(s, status string, color bool) string {
	return sgr(s, colors[status], color)
}

// RenderTree writes rows (from Tree) one per line: tree art, status mark, label and a
// status column aligned across rows (a running task with a phase shows "running (<phase>)"
// with the phase's own mark and colour; a published, ci-green, ci-red or mergeable task with
// a PR shows "<status> #<PR>"), then "⇐ joins …" for a join and "+ waits for …" for
// a task with extra dependencies not yet verified (verified, published, mergeable, ci-green,
// ci-red, landed and dropped ones are left out). With color, the mark and status are drawn in the status colour and a
// waits-for entry that is blocked or failed is red. It writes no
// counts line; callers add Counts.
func RenderTree(w io.Writer, rows []Row, color bool) error {
	var b strings.Builder
	for _, l := range lwTreeLines(rows, color, false) {
		b.WriteString(l + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// DashboardTreeLines returns the lines of rows as RenderTree draws them, without newlines,
// for the dashboard: a pending (○) row shows no status word, and no row carries its
// "+ waits for …" list, which the dashboard wraps to its pane width itself (see PaintStatus).
func DashboardTreeLines(rows []Row, color bool) []string {
	return lwTreeLines(rows, color, true)
}

// PaintStatus wraps s in the colour of status when color is set and the status has one.
func PaintStatus(s, status string, color bool) string {
	return paint(s, status, color)
}

// lwTreeLines draws rows one line each (see RenderTree). With dashboard, pending rows drop
// their status word and waits-for lists are left out (see DashboardTreeLines).
func lwTreeLines(rows []Row, color, dashboard bool) []string {
	status := map[string]string{}
	width := 0
	for _, r := range rows {
		status[r.Label] = r.Status
		width = max(width, utf8.RuneCountInString(r.Prefix+r.Connector+r.Label))
	}
	var out []string
	for _, r := range rows {
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(r.Prefix+r.Connector+r.Label))
		mark, text, c := rowStyle(r)
		line := r.Prefix + r.Connector + sgr(mark, c, color) + " " + r.Label + pad + "  "
		if !dashboard || r.Status != "pending" {
			line += sgr(text, c, color)
		}
		if len(r.Joins) > 0 {
			line += "  ⇐ joins " + strings.Join(r.Joins, ", ")
		}
		if len(r.WaitsFor) > 0 && !dashboard {
			names := make([]string, len(r.WaitsFor))
			for i, n := range r.WaitsFor {
				names[i] = n
				if s := status[n]; s == "blocked" || s == "failed" {
					names[i] = paint(n, s, color)
				}
			}
			line += "  + waits for " + strings.Join(names, ", ")
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	return out
}

// UseColor reports whether output to w should be coloured: never when noColor (the
// NO_COLOR value) is non-empty, otherwise when force is set or w is a terminal.
func UseColor(w io.Writer, noColor string, force bool) bool {
	if noColor != "" {
		return false
	}
	if force {
		return true
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
