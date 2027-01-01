package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/nowrun"
)

// runningPane is the Running now pane: what runs now and what waits (nowrun.Rows), one
// nowrun.Line per row. Header rows are kept apart from rows, so the cursor never is on one.
type runningPane struct {
	rows []nowrun.Row
	// headers are the header rows, by the index in rows of the row each is drawn above.
	headers map[int]nowrun.Row
	err     error
	cursor  int
}

// set lists the rows of snap. The cursor stays on the same row (same kind, task and what)
// while it is listed; otherwise it keeps its place, within the rows.
func (p *runningPane) set(snap snapshot) {
	var sel nowrun.Row
	had := p.cursor >= 0 && p.cursor < len(p.rows)
	if had {
		sel = p.rows[p.cursor]
	}
	p.rows, p.headers, p.err = nil, map[int]nowrun.Row{}, snap.RunningNowErr
	for _, r := range snap.RunningNow {
		if r.Kind == nowrun.KindHeader {
			p.headers[len(p.rows)] = r
			continue
		}
		p.rows = append(p.rows, r)
	}
	p.cursor = min(max(p.cursor, 0), max(len(p.rows)-1, 0))
	if !had {
		return
	}
	for i, r := range p.rows {
		if r.Kind == sel.Kind && r.TaskID == sel.TaskID && r.What == sel.What {
			p.cursor = i
			return
		}
	}
}

func (p *runningPane) move(delta int) {
	p.cursor = min(max(p.cursor+delta, 0), max(len(p.rows)-1, 0))
}

// SelectedTask returns the task id of the selected row, or "" (also for a repository command).
func (p *runningPane) SelectedTask() string {
	if p.cursor < 0 || p.cursor >= len(p.rows) {
		return ""
	}
	return p.rows[p.cursor].TaskID
}

// View draws one nowrun.Line per row and header at now, each cut to width, with the cursor row
// marked.
func (p *runningPane) View(width, height int, now time.Time) string {
	var b strings.Builder
	if p.err != nil {
		fmt.Fprintf(&b, "✗ reading what runs failed: %v\n", p.err)
	}
	if len(p.rows) == 0 {
		if p.err == nil {
			b.WriteString("nothing running\n")
		}
		return clip(b.String(), width, height)
	}
	var lines []string
	cursor := 0 // the line of the cursor row
	for i, r := range p.rows {
		if h, ok := p.headers[i]; ok {
			lines = append(lines, nowrun.Line(h, now))
		}
		mark := "  "
		if i == p.cursor {
			mark = markSelected + " "
			cursor = len(lines)
		}
		lines = append(lines, mark+nowrun.Line(r, now))
	}
	b.WriteString(window(lines, cursor, height-strings.Count(b.String(), "\n")))
	return clip(b.String(), width, height)
}
