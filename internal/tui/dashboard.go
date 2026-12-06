package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// The dashboard's panes, in focus order.
const (
	paneGoals = iota
	paneTasks
	paneNeeds
	paneCount
)

// sideBySideWidth is the terminal width from which the panes sit side by side; narrower
// terminals stack them vertically.
const sideBySideWidth = 120

// paneSep separates side-by-side panes.
const paneSep = " │ "

// Marks in front of a task row: the selection, its dependency path (ancestors) and its
// dependents (descendants).
const (
	markSelected   = ">"
	markDependency = "↑"
	markDependent  = "↓"
)

var (
	dependencyStyle = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("5"))
	dependentStyle  = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("6"))
)

// tasksPane is the Tasks pane: the selected goal's task tree (graph.Tree, drawn with the
// graph package's status colours), each row with its attempt, cost and, while running, its
// current step and how long it has run.
type tasksPane struct {
	paths  project.Paths
	color  bool
	snap   snapshot
	goal   string
	tasks  map[string]goalTask // by full id
	rows   []graph.Row         // Row.ID is the full task id
	err    error
	cursor int
}

func newTasksPane(paths project.Paths, color bool) *tasksPane {
	return &tasksPane{paths: paths, color: color}
}

// SelectedTask returns the full id of the selected task, or "".
func (p *tasksPane) SelectedTask() string {
	if p.cursor < 0 || p.cursor >= len(p.rows) {
		return ""
	}
	return p.rows[p.cursor].ID
}

// set shows goal's tasks from snap. The selection stays on the same task while the goal
// stays; a new goal selects its first task.
func (p *tasksPane) set(snap snapshot, goal string) {
	sel := p.SelectedTask()
	if goal != p.goal {
		sel, p.cursor = "", 0
	}
	p.snap, p.goal = snap, goal
	p.tasks = map[string]goalTask{}
	var gr graph.Graph
	for _, t := range snap.Tasks[goal] {
		p.tasks[t.ID] = t
		_, l := store.SplitTaskID(t.ID)
		gr.Nodes = append(gr.Nodes, graph.Node{ID: t.ID, Label: l, Status: t.Status, Phase: t.Phase})
		for _, d := range t.Deps {
			gr.Edges = append(gr.Edges, graph.Edge{From: t.ID, To: d})
		}
	}
	p.rows, p.err = nil, nil
	if len(gr.Nodes) > 0 {
		p.rows, p.err = graph.Tree(gr)
	}
	p.cursor = min(max(p.cursor, 0), max(len(p.rows)-1, 0))
	for i, r := range p.rows {
		if r.ID == sel {
			p.cursor = i
		}
	}
}

func (p *tasksPane) move(delta int) {
	p.cursor = min(max(p.cursor+delta, 0), max(len(p.rows)-1, 0))
}

// related returns the selected task's ancestors (every task it depends on, directly or not)
// and descendants (every task that depends on it).
func (p *tasksPane) related() (ancestors, descendants map[string]bool) {
	ancestors, descendants = map[string]bool{}, map[string]bool{}
	sel := p.SelectedTask()
	if sel == "" {
		return ancestors, descendants
	}
	dependents := map[string][]string{}
	for id, t := range p.tasks {
		for _, d := range t.Deps {
			dependents[d] = append(dependents[d], id)
		}
	}
	var walk func(id string, next func(string) []string, seen map[string]bool)
	walk = func(id string, next func(string) []string, seen map[string]bool) {
		for _, n := range next(id) {
			if !seen[n] {
				seen[n] = true
				walk(n, next, seen)
			}
		}
	}
	walk(sel, func(id string) []string { return p.tasks[id].Deps }, ancestors)
	walk(sel, func(id string) []string { return dependents[id] }, descendants)
	return ancestors, descendants
}

func (p *tasksPane) View(width, height int, now time.Time) string {
	if p.goal == "" {
		return "no goal selected"
	}
	if len(p.rows) == 0 && p.err == nil {
		status := ""
		for _, g := range p.snap.Goals {
			if g.ID == p.goal {
				status = g.Status
			}
		}
		return clip(fmt.Sprintf("%s has no tasks yet (the plan is %s): press A to approve it", p.goal, status), width, height)
	}
	if p.err != nil {
		return clip(fmt.Sprintf("✗ drawing the tree of %s failed: %v", p.goal, p.err), width, height)
	}
	lines := graph.DashboardTreeLines(p.rows, p.color)
	status := map[string]string{}
	for _, r := range p.rows {
		status[r.Label] = r.Status
	}
	acts := activities(p.paths, p.snap.Running, p.snap.Stages)
	anc, desc := p.related()
	var rows []string
	cursorRow := 0 // the last line of the selected task; waits-for lists may wrap
	var counts graph.Graph
	for i, r := range p.rows {
		counts.Nodes = append(counts.Nodes, graph.Node{ID: r.ID, Status: r.Status})
		mark := " "
		switch {
		case i == p.cursor:
			mark = markSelected
		case anc[r.ID]:
			mark = dependencyStyle.Render(markDependency)
		case desc[r.ID]:
			mark = dependentStyle.Render(markDependent)
		}
		t := p.tasks[r.ID]
		attempt := "-"
		if t.Attempt > 0 {
			attempt = fmt.Sprintf("#%d", t.Attempt)
		}
		line := ""
		if i < len(lines) {
			line = lines[i]
		}
		lead := fmt.Sprintf("%s %-3s %6s  ", mark, attempt, fmt.Sprintf("$%.2f", t.Cost))
		row := lead + line
		if a, ok := acts[r.ID]; ok {
			row += fmt.Sprintf("  ▸ %s %s", a.Step, fmtElapsed(now.Sub(a.Since)))
			if a.Detail != "" && a.Detail != "-" {
				row += " · " + a.Detail
			}
		}
		names := make([]string, len(r.WaitsFor))
		for k, n := range r.WaitsFor {
			names[k] = n
			if s := status[n]; s == "blocked" || s == "failed" {
				names[k] = graph.PaintStatus(n, s, p.color)
			}
		}
		indent := lipgloss.Width(lead) + lipgloss.Width(r.Prefix+r.Connector) + 4
		rows = append(rows, lwWrapWaits(row, names, indent, width)...)
		if i == p.cursor {
			cursorRow = len(rows) - 1
		}
	}
	footer := graph.Counts(counts) + "\n" + markDependency + " dependency path  " + markDependent + " dependents"
	body := window(rows, cursorRow, height-2)
	return clip(body+"\n"+footer, width, height)
}

// needsPane is the Needs you pane: the items of Options.Needs.
type needsPane struct {
	items  []needs.Item
	err    error
	cursor int
}

func (p *needsPane) set(snap snapshot) {
	sel, selKind := p.selected()
	p.items, p.err = snap.Needs, snap.NeedsErr
	p.cursor = min(max(p.cursor, 0), max(len(p.items)-1, 0))
	for i, it := range p.items {
		if it.Kind == selKind.Kind && it.GoalID == selKind.GoalID && it.TaskID == sel {
			p.cursor = i
		}
	}
}

// selected returns the selected item's task id (may be "" for goal-level items) and the item.
func (p *needsPane) selected() (string, needs.Item) {
	if p.cursor < 0 || p.cursor >= len(p.items) {
		return "", needs.Item{}
	}
	return p.items[p.cursor].TaskID, p.items[p.cursor]
}

// SelectedTask returns the task id of the selected item, or "".
func (p *needsPane) SelectedTask() string {
	id, _ := p.selected()
	return id
}

func (p *needsPane) move(delta int) {
	p.cursor = min(max(p.cursor+delta, 0), max(len(p.items)-1, 0))
}

func (p *needsPane) View(width, height int) string {
	var b strings.Builder
	if p.err != nil {
		fmt.Fprintf(&b, "✗ reading Needs you failed: %v\n", p.err)
	}
	if len(p.items) == 0 {
		if p.err == nil {
			b.WriteString("nothing needs you\n")
		}
		return clip(b.String(), width, height)
	}
	var rows []string
	cursorRow := 0 // the row of the selected item; PR URL lines make rows outnumber items
	for i, it := range p.items {
		mark := "  "
		if i == p.cursor {
			mark = "> "
		}
		id := it.TaskID
		if id == "" {
			id = it.GoalID
		}
		if it.Kind == needs.KindMerge && it.Round > 0 {
			id += fmt.Sprintf(" (round %d)", it.Round) // first: the narrow pane truncates the end
		}
		row := mark + id + " — " + it.What
		if it.Key != "" {
			row += " [" + it.Key + "]"
		}
		if i == p.cursor {
			cursorRow = len(rows)
		}
		rows = append(rows, row)
		if it.Kind == needs.KindMerge && it.PRURL != "" {
			rows = append(rows, "    "+it.PRURL)
		}
	}
	b.WriteString(window(rows, cursorRow, height-strings.Count(b.String(), "\n")))
	return clip(b.String(), width, height)
}

// pane is one rendered pane of the layout.
type pane struct {
	title string
	body  func(width, height int) string
}

// paneBlock renders pane i as a title line plus its body, exactly w x h.
func paneBlock(panes []pane, focus, i, w, h int) []string {
	title := otherTab.Render(panes[i].title)
	if i == focus {
		title = activeTab.Render(panes[i].title)
	}
	lines := []string{truncate(title, w)}
	if h > 1 {
		body := clip(panes[i].body(w, h-1), w, h-1)
		lines = append(lines, strings.Split(body, "\n")...)
	}
	for len(lines) < h {
		lines = append(lines, "")
	}
	return lines[:h]
}

// joinCols puts equally tall cells of the given widths side by side, separated by paneSep.
func joinCols(cols [][]string, widths []int, height int) []string {
	out := make([]string, height)
	for r := range height {
		var b strings.Builder
		for i := range cols {
			cell := cols[i][r]
			if i < len(cols)-1 {
				cell += strings.Repeat(" ", max(0, widths[i]-lipgloss.Width(cell))) + dim.Render(paneSep)
			}
			b.WriteString(cell)
		}
		out[r] = b.String()
	}
	return out
}

// layoutWide draws panes (Goals, Tasks, Needs you) and the output panel into width x height:
// Goals | Tasks (40/60) on top, the output panel and Needs you (40/60) below. The bottom
// row gets a third of the height, at least 6 lines.
func layoutWide(panes []pane, output func(w, h int) string, focus, width, height int) string {
	sep := lipgloss.Width(paneSep)
	bottomH := min(max(6, height/3), max(1, height-2))
	topH := max(1, height-bottomH)
	inner := width - sep
	gw := inner * 40 / 100
	top := joinCols([][]string{paneBlock(panes, focus, 0, gw, topH), paneBlock(panes, focus, 1, inner-gw, topH)}, []int{gw, inner - gw}, topH)
	ow := inner * 40 / 100
	outBlock := func(w, h int) []string {
		lines := []string{truncate(dim.Render("── output "+strings.Repeat("─", max(0, w-10))), w)}
		if h > 1 {
			lines = append(lines, strings.Split(clip(output(w, h-1), w, h-1), "\n")...)
		}
		for len(lines) < h {
			lines = append(lines, "")
		}
		return lines[:h]
	}
	bottom := joinCols([][]string{outBlock(ow, bottomH), paneBlock(panes, focus, 2, inner-ow, bottomH)}, []int{ow, inner - ow}, bottomH)
	return strings.Join(append(top, bottom...), "\n")
}

// layout draws the panes stacked (Goals, Tasks, Needs you) into width x height, or side by
// side from sideBySideWidth columns. Each pane has a title line; focus is the focused pane.
func layout(panes []pane, focus, width, height int) string {
	if width >= sideBySideWidth {
		inner := width - (len(panes)-1)*lipgloss.Width(paneSep)
		widths := []int{inner * 38 / 100, 0, inner * 24 / 100}
		widths[1] = inner - widths[0] - widths[2]
		cols := make([][]string, len(panes))
		for i := range panes {
			cols[i] = paneBlock(panes, focus, i, widths[i], height)
		}
		return strings.Join(joinCols(cols, widths, height), "\n")
	}
	// Stacked: Goals and Needs you get a quarter of the height each, Tasks the rest.
	heights := []int{max(2, height/4), 0, max(2, height/4)}
	heights[1] = max(2, height-heights[0]-heights[2])
	var out []string
	for i := range panes {
		out = append(out, paneBlock(panes, focus, i, width, heights[i])...)
	}
	return strings.Join(out, "\n")
}

// lwWrapWaits appends "+ waits for" and names (comma separated) to row, starting
// continuation lines indented by indent columns whenever the next word would pass width.
// A width of zero or less means no limit; without names it returns just row.
func lwWrapWaits(row string, names []string, indent, width int) []string {
	if len(names) == 0 {
		return []string{row}
	}
	if width > 0 && indent > width/2 {
		indent = min(4, width/2)
	}
	pad := strings.Repeat(" ", indent)
	words := []string{"+ waits for"}
	for k, n := range names {
		if k < len(names)-1 {
			n += ","
		}
		words = append(words, n)
	}
	var out []string
	cur, sep := row, "  "
	for _, w := range words {
		if width > 0 && lipgloss.Width(cur)+lipgloss.Width(sep+w) > width {
			out = append(out, cur)
			cur, sep = pad, ""
		}
		cur += sep + w
		sep = " "
	}
	return append(out, cur)
}
