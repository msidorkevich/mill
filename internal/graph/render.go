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
	"published": "34",
	"verified":  "34",
	"running":   "33",
	"pending":   "90",
	"blocked":   "31",
	"failed":    "31",
	"dropped":   "2",
}

// paint wraps s in the colour of status when color is set and the status has one.
func paint(s, status string, color bool) string {
	c, ok := colors[status]
	if !color || !ok {
		return s
	}
	return "\x1b[" + c + "m" + s + "\x1b[0m"
}

// RenderTree writes rows (from Tree) one per line: tree art, status mark, label and a
// status column aligned across rows, then "⇐ joins …" for a join and "+ waits for …" for
// a task with extra dependencies not yet verified (verified, published, landed and dropped
// ones are left out). With color, the mark and status are drawn in the status colour and a
// waits-for entry that is blocked or failed is red. It writes no
// counts line; callers add Counts.
func RenderTree(w io.Writer, rows []Row, color bool) error {
	status := map[string]string{}
	width := 0
	for _, r := range rows {
		status[r.Label] = r.Status
		width = max(width, utf8.RuneCountInString(r.Prefix+r.Connector+r.Label))
	}
	var b strings.Builder
	for _, r := range rows {
		pad := strings.Repeat(" ", width-utf8.RuneCountInString(r.Prefix+r.Connector+r.Label))
		line := r.Prefix + r.Connector + paint(Mark(r.Status), r.Status, color) + " " + r.Label + pad +
			"  " + paint(r.Status, r.Status, color)
		if len(r.Joins) > 0 {
			line += "  ⇐ joins " + strings.Join(r.Joins, ", ")
		}
		if len(r.WaitsFor) > 0 {
			names := make([]string, len(r.WaitsFor))
			for i, n := range r.WaitsFor {
				names[i] = n
				if s := status[n]; s == "blocked" || s == "failed" {
					names[i] = paint(n, s, color)
				}
			}
			line += "  + waits for " + strings.Join(names, ", ")
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	_, err := io.WriteString(w, b.String())
	return err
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
