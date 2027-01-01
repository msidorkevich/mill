package tui

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// The dashboard's panes, in focus order.
const (
	paneGoals = iota
	paneTasks
	paneNeeds
	paneRunning
	paneCount
)

// sideBySideWidth is the terminal width from which the dashboard uses the wide layout
// (layoutWide); narrower terminals use the stacked one (layout).
const sideBySideWidth = 120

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
// graph package's status colours), each row with its attempt, cost and, while running or
// claimed, its current step and how long it has taken.
type tasksPane struct {
	paths project.Paths
	root  string // the selected goal's repository root, for its keeper watch
	// auto returns the note on the mill run the dashboard started in the repository at root
	// (autoWatchLine); nil = none.
	auto  func(root string, now time.Time) string
	color bool
	snap  snapshot
	goal  string
	tasks map[string]goalTask // by full id
	gates map[string]string   // the state of each task's latest gate command (waits.GateStates)
	rows  []graph.Row         // Row.ID is the full task id
	err   error
	// combined is set when the pane shows the combined check row above the task rows; cursor
	// 0 is then that row.
	combined bool
	cursor   int
	// read lists a draft goal's planned tasks (Options.Planned); nil = none. The planned fields
	// hold the last read: for goal plannedGoal whose stored plan was plannedPlan.
	read        func(ctx context.Context, goal store.Goal) ([]planview.Task, error)
	plannedGoal string
	plannedPlan []byte
	planned     []planview.Task
	plannedErr  error
}

func newTasksPane(paths project.Paths, color bool) *tasksPane {
	return &tasksPane{paths: paths, color: color}
}

// SelectedTask returns the full id of the selected task, or "" (also on the combined check row).
func (p *tasksPane) SelectedTask() string {
	i := p.cursor - p.top()
	if i < 0 || i >= len(p.rows) {
		return ""
	}
	return p.rows[i].ID
}

// SelectedPlanned returns the selected planned task of a draft goal, or nil.
func (p *tasksPane) SelectedPlanned() *planview.Task {
	i := p.cursor - p.top()
	if !p.showsPlanned() || p.plannedErr != nil || i < 0 || i >= len(p.planned) {
		return nil
	}
	t := p.planned[i]
	return &t
}

// top is the number of rows above the task rows: 1 with the combined check row.
func (p *tasksPane) top() int {
	if p.combined {
		return 1
	}
	return 0
}

// combinedSelected reports whether the combined check row is selected.
func (p *tasksPane) combinedSelected() bool { return p.combined && p.cursor == 0 }

// set shows goal's tasks from snap. The selection stays on the same task while the goal
// stays; a new goal selects its first task.
func (p *tasksPane) set(snap snapshot, goal string) {
	sel, onCombined := p.SelectedTask(), p.combinedSelected()
	if goal != p.goal {
		sel, onCombined, p.cursor = "", false, 0
	}
	p.snap, p.goal = snap, goal
	p.combined = snap.Combined.shownFor(goal)
	p.tasks = map[string]goalTask{}
	p.gates = waits.GateStates(snap.Commands)
	var gr graph.Graph
	for _, t := range snap.Tasks[goal] {
		p.tasks[t.ID] = t
		_, l := store.SplitTaskID(t.ID)
		gr.Nodes = append(gr.Nodes, graph.Node{ID: t.ID, Label: l, Status: t.Status, Phase: waits.GatePhase(t.Phase, p.gates[t.ID])})
		for _, d := range t.Deps {
			gr.Edges = append(gr.Edges, graph.Edge{From: t.ID, To: d})
		}
	}
	p.rows, p.err = nil, nil
	if len(gr.Nodes) > 0 {
		p.rows, p.err = graph.Tree(gr)
	}
	p.readPlanned(snap, goal)
	p.cursor = min(max(p.cursor, 0), max(len(p.rows)+len(p.planned)-1+p.top(), 0))
	for i, r := range p.rows {
		if r.ID == sel {
			p.cursor = i + p.top()
		}
	}
	if onCombined && p.combined {
		p.cursor = 0
	}
}

func (p *tasksPane) move(delta int) {
	p.cursor = min(max(p.cursor+delta, 0), max(len(p.rows)+len(p.planned)-1+p.top(), 0))
}

// showsPlanned reports whether the pane lists the planned tasks of the selected draft goal: it
// has no tasks yet and a plan read is available.
func (p *tasksPane) showsPlanned() bool {
	return p.read != nil && len(p.rows) == 0 && p.err == nil && p.plannedGoal == p.goal && p.goal != ""
}

// readPlanned reads goal's planned tasks when it is a draft goal without tasks and the goal or
// its stored plan differs from the last read. Otherwise it keeps the last read or clears it.
func (p *tasksPane) readPlanned(snap snapshot, goal string) {
	var g store.Goal
	for _, c := range snap.Goals {
		if c.ID == goal {
			g = c
		}
	}
	if p.read == nil || len(p.rows) > 0 || g.ID == "" || g.Status != store.GoalDraft {
		p.plannedGoal, p.plannedPlan, p.planned, p.plannedErr = "", nil, nil, nil
		return
	}
	if p.plannedGoal == g.ID && bytes.Equal(p.plannedPlan, g.Plan) {
		return
	}
	p.plannedGoal, p.plannedPlan = g.ID, bytes.Clone(g.Plan)
	p.planned, p.plannedErr = p.read(context.Background(), g)
}

// plannedView draws the planned tasks of a draft goal: a header, one row per task and the
// total estimate.
func (p *tasksPane) plannedView(width, height int, now time.Time) string {
	var b strings.Builder
	b.WriteString(p.keeperHeader(now))
	fmt.Fprintf(&b, "%s: planned (not created until approved): press A to approve\n", p.goal)
	if p.plannedErr != nil {
		fmt.Fprintf(&b, "✗ reading the planned tasks of %s failed: %v\n", p.goal, p.plannedErr)
		return clip(b.String(), width, height)
	}
	var rows []string
	var lo, hi float64
	known := true
	for i, t := range p.planned {
		mark := " "
		if i+p.top() == p.cursor {
			mark = markSelected
		}
		model, deps := t.Model, "-"
		if model == "" {
			model = "-"
		}
		if len(t.DependsOn) > 0 {
			deps = strings.Join(t.DependsOn, ",")
		}
		est := "no estimate"
		if t.CostLowUSD != nil && t.CostHighUSD != nil {
			est = fmt.Sprintf("$%.2f-$%.2f", *t.CostLowUSD, *t.CostHighUSD)
			lo += *t.CostLowUSD
			hi += *t.CostHighUSD
		} else {
			known = false
		}
		rows = append(rows, fmt.Sprintf("%s %s  %s  %s  deps: %s  %s  planned", mark, t.ID, t.Size, model, deps, est))
	}
	total := "total estimate: none"
	if known && len(p.planned) > 0 {
		total = fmt.Sprintf("total estimate: $%.2f-$%.2f", lo, hi)
	} else if len(p.planned) > 0 {
		total = fmt.Sprintf("total estimate: $%.2f-$%.2f (some tasks have no estimate)", lo, hi)
	}
	cursorRow := max(p.cursor-p.top(), 0)
	b.WriteString(window(rows, cursorRow, height-strings.Count(b.String(), "\n")-1))
	b.WriteString("\n" + total)
	return clip(b.String(), width, height)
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
	if p.showsPlanned() && (p.plannedErr != nil || len(p.planned) > 0) {
		return p.plannedView(width, height, now)
	}
	if len(p.rows) == 0 && p.err == nil {
		status := ""
		for _, g := range p.snap.Goals {
			if g.ID == p.goal {
				status, _ = shownStatus(p.snap, g)
			}
		}
		return clip(p.keeperHeader(now)+fmt.Sprintf("%s has no tasks yet (the plan is %s): press A to approve it", p.goal, status), width, height)
	}
	if p.err != nil {
		return clip(p.keeperHeader(now)+fmt.Sprintf("✗ drawing the tree of %s failed: %v", p.goal, p.err), width, height)
	}
	keeper := p.keeperHeader(now) // not a row: the cursor never stops on it
	lines := graph.DashboardTreeLines(p.rows, p.color)
	status := map[string]string{}
	for _, r := range p.rows {
		status[r.Label] = r.Status
	}
	acts := activities(p.paths, p.snap.Running, gateStages(p.snap.Stages, p.gates), p.snap.Claims, func(id string) string { return p.tasks[id].Reason })
	anc, desc := p.related()
	var rows []string
	cursorRow := 0 // the last line of the selected task; waits-for lists may wrap
	if p.combined {
		mark := " "
		if p.cursor == 0 {
			mark = markSelected
		}
		rows = append(rows, mark+" "+p.snap.Combined.row(now))
	}
	var counts graph.Graph
	for i, r := range p.rows {
		counts.Nodes = append(counts.Nodes, graph.Node{ID: r.ID, Status: r.Status})
		mark := " "
		switch {
		case i+p.top() == p.cursor:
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
		why := rowWaiting(t)
		if w, ok := p.snap.Waiting[r.ID]; ok && w.What != "" && !t.WaitDead {
			why = w.What // a PR that waits to be merged: its waiting text replaces a merge hint
		}
		if why != "" {
			if note := waitingNote(p.goal, why, width-lipgloss.Width(row)-3); note != "" {
				row += " · " + note
			}
		}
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
		if i+p.top() == p.cursor {
			cursorRow = len(rows) - 1
		}
	}
	footer := graph.Counts(counts) + "\n" + markDependency + " dependency path  " + markDependent + " dependents"
	body := window(rows, cursorRow, height-2-strings.Count(keeper, "\n"))
	return clip(keeper+body+"\n"+footer, width, height)
}

// keeperHeader returns the selected goal's keeper line (see keeperLine) and a newline, or "".
func (p *tasksPane) keeperHeader(now time.Time) string {
	// The watches record the repository's root; p.root is "" for the start repository.
	line, warn, ok := keeperLine(p.snap, p.goal, p.paths.Root, now)
	if p.auto != nil {
		if note := p.auto(p.root, now); note != "" && p.snap.KeeperErr == nil {
			line, warn, ok = note, true, true
		}
	}
	var out string
	if ok {
		if warn && p.color {
			line = warningStyle.Render(line)
		}
		out = line + "\n"
	}
	for _, r := range keeperWorkRows(p.snap, p.goal, now) {
		out += r + "\n"
	}
	for _, r := range keeperHistory(p.snap, p.goal, now) {
		out += r + "\n"
	}
	return out
}

// needsPane is the Needs you pane: the dashboard's own items, then the items of Options.Needs.
type needsPane struct {
	items  []needs.Item
	local  []needs.Item // the dashboard's own items, listed first (Model.runExits)
	err    error
	cursor int
	color  bool
}

// set lists the dashboard's own items (setLocal) and the snapshot's items.
func (p *needsPane) set(snap snapshot) {
	sel, selKind := p.selected()
	p.items, p.err = append(slices.Clone(p.local), snap.Needs...), snap.NeedsErr
	p.cursor = min(max(p.cursor, 0), max(len(p.items)-1, 0))
	for i, it := range p.items {
		if it.Kind == selKind.Kind && it.GoalID == selKind.GoalID && it.TaskID == sel {
			p.cursor = i
		}
	}
}

// setLocal replaces the dashboard's own items and lists them with the snapshot's items.
func (p *needsPane) setLocal(local []needs.Item, snap snapshot) {
	p.local = local
	p.set(snap)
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
		id := it.Subject()
		if it.Kind == needs.KindMerge && it.Round > 0 {
			id += fmt.Sprintf(" (round %d)", it.Round) // first: the narrow pane truncates the end
		}
		if it.CILabel != "" {
			id += " " + graph.PaintStatus(it.CILabel, it.CILabel, p.color)
		}
		row := mark + id + " — " + it.What
		if it.Key != "" && !it.Info {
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

// rowCount is the number of lines the pane shows without scrolling: its items (merge items with
// a PR URL take two), the error line, or the "nothing needs you" line.
func (p *needsPane) rowCount() int {
	n := 0
	if p.err != nil {
		n++
	}
	if len(p.items) == 0 {
		return max(n, 1)
	}
	for _, it := range p.items {
		n++
		if it.Kind == needs.KindMerge && it.PRURL != "" {
			n++
		}
	}
	return n
}

// pane is one rendered pane of the layout.
type pane struct {
	title string
	body  func(width, height int) string
}

// The wide layout's output panel height and the least height of a pane's frame.
const (
	wideOutputHeight = 8
	widePaneMin      = 4
)

// wideHeights splits height into Goals, Tasks, Needs you and output: Goals its goalsRows plus
// borders (between 4 and 25%), Needs you its needsRows plus borders (between 4 and 30%), output
// 8 lines and Tasks the rest (at least 6). Short heights shrink output, then Needs you, then
// Goals to 4 lines, and shorter ones in the same order to 1 line.
func wideHeights(goalsRows, needsRows, height int) (goalsH, tasksH, needsH, outputH int) {
	goalsH = max(widePaneMin, min(goalsRows+2, height*25/100))
	needsH = max(widePaneMin, min(needsRows+2, height*30/100))
	outputH = wideOutputHeight
	for _, least := range []int{widePaneMin, 1} {
		for _, h := range []*int{&outputH, &needsH, &goalsH} {
			short := 6 - (height - goalsH - needsH - outputH)
			*h -= max(0, min(short, *h-least))
		}
	}
	return goalsH, max(1, height-goalsH-needsH-outputH), needsH, outputH
}

// layoutWide draws panes (Goals, Tasks, Needs you, Running now) and the output panel into
// width x height, for terminals of at least sideBySideWidth columns: Goals, the Tasks row,
// Needs you and output stacked in that order, with the heights of wideHeights. The Tasks row
// holds Tasks and Running now side by side, both as tall as the Tasks area; their widths
// follow the content (wideSplit). Goals is sized to the lines its body draws, so the goal row width
// the caller passes is not used. needsRows is the number of Needs you rows. The focused pane's
// frame uses the focus style; output is never focused.
func layoutWide(panes []pane, output func(w, h int) string, _ func(titleMax int) int, needsRows, focus, width, height int, st frameStyles) string {
	goalsRows := strings.Count(strings.TrimRight(panes[paneGoals].body(width-2, height), "\n"), "\n") + 1
	goalsH, tasksH, needsH, outputH := wideHeights(goalsRows, needsRows, height)
	box := func(i, w, h int) []string {
		return frameBox(panes[i].title, panes[i].body, w, h, i == focus, st)
	}
	tasksW := wideSplit(naturalWidth(panes[paneTasks].body, width, tasksH), naturalWidth(panes[paneRunning].body, width, tasksH), width)
	lines := box(paneGoals, width, goalsH)
	lines = append(lines, sideBySide(box(paneTasks, tasksW, tasksH), box(paneRunning, width-tasksW, tasksH))...)
	lines = append(lines, box(paneNeeds, width, needsH)...)
	lines = append(lines, frameBox("output", output, width, outputH, false, st)...)
	return strings.Join(lines, "\n")
}

const (
	// wideSplitMin is the least width (borders included) a pane of the Tasks row keeps when
	// both want more than the terminal has.
	wideSplitMin = 30
	// wideSplitQuantum is what natural widths are rounded up to a multiple of, so small content
	// changes do not move the split on every frame.
	wideSplitQuantum = 4
)

// wideSplit returns the width of Tasks in a Tasks row of width columns, given the natural
// widths (borders included) of Tasks and Running now. Natural widths are rounded up to a
// multiple of wideSplitQuantum. When both fit, Running now gets its natural width and Tasks the
// rest. Otherwise each pane gets at least min(wideSplitMin, width/2); a pane at or below the
// minimum keeps it and the other gets the rest, and two larger panes share the columns left
// after the minimums in proportion to their natural widths (the remainder to Tasks). The result
// is in [1, width-1]; Running now gets width - tasksW.
func wideSplit(tasksNat, runningNat, width int) (tasksW int) {
	up := func(n int) int { return (max(n, 0) + wideSplitQuantum - 1) / wideSplitQuantum * wideSplitQuantum }
	tasksNat, runningNat = up(tasksNat), up(runningNat)
	least := min(wideSplitMin, width/2)
	switch {
	case tasksNat+runningNat <= width:
		tasksW = width - runningNat
	case runningNat <= least:
		tasksW = width - least
	case tasksNat <= least:
		tasksW = least
	default:
		extraRunning := (width - 2*least) * runningNat / (tasksNat + runningNat)
		tasksW = width - least - extraRunning
	}
	return max(1, min(width-1, tasksW))
}

// naturalWidth is the width a pane needs to show body without cutting: the widest line body
// draws at (width-2, height) once trailing spaces are trimmed, plus 2 for the border.
func naturalWidth(body func(w, h int) string, width, height int) int {
	widest := 0
	for _, l := range strings.Split(body(width-2, height), "\n") {
		widest = max(widest, lipgloss.Width(strings.TrimRight(l, " ")))
	}
	return widest + 2
}

// sideBySide joins the lines of two frames of the same height: each left line followed by the
// right line beside it.
func sideBySide(left, right []string) []string {
	out := make([]string, max(len(left), len(right)))
	for i := range out {
		if i < len(left) {
			out[i] = left[i]
		}
		if i < len(right) {
			out[i] += right[i]
		}
	}
	return out
}

// stackedHeights splits height into Goals, Tasks, Needs you and output: output a quarter (at
// least 3), Goals and Needs you a quarter each of what is left (at least 3), Tasks the rest (at
// least 2, its border).
func stackedHeights(height int) (goalsH, tasksH, needsH, outputH int) {
	outputH = max(3, height/4)
	goalsH = max(3, (height-outputH)/4)
	needsH = goalsH
	return goalsH, max(2, height-outputH-goalsH-needsH), needsH, outputH
}

// stackedRunning splits the Tasks share of stackedHeights between Tasks and Running now:
// Running now a third of it (at least 3 lines), Tasks the rest, which keeps at least its
// border (2 lines); Running now gives way first.
func stackedRunning(share int) (tasksH, runningH int) {
	runningH = max(0, min(max(3, share/3), share-2))
	return share - runningH, runningH
}

// layout draws panes (Goals, Tasks, Needs you, Running now) and the output panel into width x
// height, for terminals narrower than sideBySideWidth: Goals, Tasks, Running now, Needs you
// and output stacked in that order, each in a full-width frame. Running now takes its height
// from the Tasks share (stackedRunning). The focused pane's frame uses the focus style; output
// is never focused.
func layout(panes []pane, output func(w, h int) string, focus, width, height int, st frameStyles) string {
	goalsH, share, needsH, outputH := stackedHeights(height)
	tasksH, runningH := stackedRunning(share)
	var lines []string
	for _, p := range []struct{ i, h int }{{paneGoals, goalsH}, {paneTasks, tasksH}, {paneRunning, runningH}, {paneNeeds, needsH}} {
		lines = append(lines, frameBox(panes[p.i].title, panes[p.i].body, width, p.h, p.i == focus, st)...)
	}
	lines = append(lines, frameBox("output", output, width, outputH, false, st)...)
	return strings.Join(lines, "\n")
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
