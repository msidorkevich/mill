package tui

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/goalstatus"
	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// goalsView is the Goals pane: every goal, newest first, with its progress, spend and a
// mark when it has Needs-you items.
type goalsView struct {
	cmds *commands
	// dir returns the directory a command on the goal runs in; ok is false when its repository
	// is gone (the status line then says why).
	dir       func(verb string, g store.Goal) (dir string, ok bool)
	run       func(dir, goal string) tea.Cmd // runs the goal (Model.runGoal)
	toggleRun func(g store.Goal) tea.Cmd     // starts or interrupts the goal's mill run (Model.toggleGoalRun)
	snap      snapshot
	cursor    int
	input     textinput.Model
	inputing  bool
	loading   bool // a read is in flight or pending: a missing goal may not be listed yet
	color     bool // draw the status column in its status colour
}

func newGoalsView(cmds *commands, dir func(string, store.Goal) (string, bool)) *goalsView {
	in := textinput.New()
	in.Placeholder = "describe the goal"
	in.Prompt = "new goal: "
	return &goalsView{cmds: cmds, dir: dir, input: in, snap: snapshot{Unread: true}}
}

func (v *goalsView) CapturingInput() bool { return v.inputing }

func (v *goalsView) selected() (store.Goal, bool) {
	if v.cursor < 0 || v.cursor >= len(v.snap.Goals) {
		return store.Goal{}, false
	}
	return v.snap.Goals[v.cursor], true
}

func (v *goalsView) SelectedTask() string { return "" }

func (v *goalsView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case snapshot:
		v.snap = msg
		if v.cursor >= len(v.snap.Goals) {
			v.cursor = len(v.snap.Goals) - 1
		}
		if v.cursor < 0 {
			v.cursor = 0
		}
		return nil
	case tea.KeyMsg:
		if v.inputing {
			return v.updateInput(msg)
		}
		return v.updateKey(msg)
	}
	if v.inputing {
		var cmd tea.Cmd
		v.input, cmd = v.input.Update(msg)
		return cmd
	}
	return nil
}

func (v *goalsView) updateInput(msg tea.KeyMsg) tea.Cmd {
	switch msg.Type {
	case tea.KeyEsc:
		v.inputing = false
		v.input.Blur()
		v.input.Reset()
		return nil
	case tea.KeyEnter:
		text := strings.TrimSpace(v.input.Value())
		if text == "" {
			v.cmds.note("plan: type the goal first (esc cancels)")
			return nil
		}
		v.inputing = false
		v.input.Blur()
		v.input.Reset()
		return v.cmds.start("", "plan", text) // a new goal belongs to the start repository
	}
	var cmd tea.Cmd
	v.input, cmd = v.input.Update(msg)
	return cmd
}

func (v *goalsView) updateKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "up":
		if v.cursor > 0 {
			v.cursor--
		}
	case "down":
		if v.cursor < len(v.snap.Goals)-1 {
			v.cursor++
		}
	case "n":
		v.inputing = true
		return v.input.Focus()
	case "R":
		g, ok := v.selected()
		if !ok {
			v.noGoal("run", "no goal selected")
			return nil
		}
		dir, ok := v.dir("run", g)
		if !ok {
			return nil
		}
		return v.run(dir, g.ID)
	case "k":
		g, ok := v.selected()
		if !ok {
			v.noGoal("run", "no goal selected")
			return nil
		}
		return v.toggleRun(g)
	}
	return nil
}

// noGoal notes why verb found no goal: the dashboard still loading, or text.
func (v *goalsView) noGoal(verb, text string) {
	if v.loading {
		text = loadingText
	}
	v.cmds.note("%s: %s", verb, text)
}

const (
	goalsLoadingText = "loading goals…"
	goalsNoneText    = "no goals yet: press n to plan one"
)

// goalsClosedHiddenText is the line shown when only closed goals exist and they are hidden.
func goalsClosedHiddenText(n int) string {
	return fmt.Sprintf("no open goals: %d closed goals are hidden; `mill tui --all` shows them; press n to plan one", n)
}

// emptyText is the line shown when no goal is listed.
func (v *goalsView) emptyText() string {
	switch {
	case v.snap.Unread:
		return goalsLoadingText
	case v.snap.ClosedHidden > 0:
		return goalsClosedHiddenText(v.snap.ClosedHidden)
	}
	return goalsNoneText
}

func (v *goalsView) View(width, height int) string {
	var b strings.Builder
	if v.snap.Err != nil {
		fmt.Fprintf(&b, "✗ reading the store failed: %v\n", v.snap.Err)
	}
	if v.inputing {
		b.WriteString(v.input.View() + "\n")
	}
	b.WriteString(v.planningLines())
	if len(v.snap.Goals) == 0 {
		b.WriteString(v.emptyText() + "\n")
		return clip(b.String(), width, height)
	}
	cols := v.columns()
	titleMax := goalTitleMax
	if width > 0 {
		// The title column gives way first: it gets what the other columns leave.
		titleMax = max(0, min(titleMax, width-cols.fixedWidth()))
	}
	rows := v.rows(cols, titleMax)
	b.WriteString(window(rows, v.cursor, height-strings.Count(b.String(), "\n")-1))
	b.WriteString("\nn new plan  A/enter approve  R run  k run goal (again: interrupt)\n")
	return clip(b.String(), width, height)
}

// planningTextMax is the most cells of a goal text shown in a planning line.
const planningTextMax = 60

// planningLines draws one line per live planning run, or the error of reading them.
func (v *goalsView) planningLines() string {
	var b strings.Builder
	if v.snap.PlanningErr != nil {
		fmt.Fprintf(&b, "✗ reading planning runs failed: %v\n", v.snap.PlanningErr)
	}
	for _, r := range v.snap.Planning {
		fmt.Fprintf(&b, "planning: %q (pid %d, started %s ago)\n",
			frameFitTitle(strx.OneLine(r.GoalText), planningTextMax), r.PID, keeperDur(v.snap.At.Sub(r.StartedAt)))
	}
	for _, e := range v.snap.RunsErr {
		fmt.Fprintf(&b, "✗ reading the run lock of %s failed: %v\n", e.Repo, e.Err)
	}
	for _, r := range v.snap.Runs {
		b.WriteString(runServesLine(r) + "\n")
	}
	return b.String()
}

// runServesLine is the line of a held run: its pid, the goals it serves and when it started.
func runServesLine(r runServes) string {
	serves := "every goal of " + r.Repo
	if !r.Every {
		serves = strings.Join(r.Goals, ", ")
	}
	line := fmt.Sprintf("run: pid %d serves %s", r.PID, serves)
	if !r.Started.IsZero() {
		line += " (started " + r.Started.Local().Format("15:04") + ")"
	}
	if r.Stale != "" {
		line += " [stale: " + strx.OneLine(r.Stale) + "]"
	}
	return line
}

// goalColumns holds the widths of the goal rows' columns that depend on the goals.
type goalColumns struct {
	id, repo, status, count, cost int // repo is zero when no goal has a repository
}

// columns reserves the column widths, so that they stay put while goals change.
func (v *goalsView) columns() goalColumns {
	c := goalColumns{id: goalIDMin, cost: goalCostMin}
	for _, s := range store.GoalStatuses {
		c.status = max(c.status, lipgloss.Width(goalStatusCell(s)))
	}
	for _, g := range v.snap.Goals {
		c.id = max(c.id, lipgloss.Width(g.ID))
		// The repository column shows once a goal has a recorded repository; until then every
		// goal belongs to the start repository.
		if g.Repo.Root != "" {
			c.repo = max(c.repo, lipgloss.Width(repoName(g.Repo.Root)))
		}
		done, total := goalProgress(v.snap.Tasks[g.ID])
		c.count = max(c.count, len(fmt.Sprintf("%d/%d", done, total)))
		c.cost = max(c.cost, len(fmt.Sprintf("$%.2f", v.snap.Spend[g.ID])))
	}
	return c
}

// fixedWidth is the width of a row without its title.
func (c goalColumns) fixedWidth() int {
	// cursor, ID, status, progress bar and count, cost and needs mark, each followed by a space
	w := 2 + c.id + 1 + c.status + 1 + progressWidth + 2 + 1 + c.count + 1 + c.cost + 1 + len(needsMark) + 1
	if c.repo > 0 {
		w += c.repo + 1
	}
	return w
}

// rows draws one line per goal, with titles cut to titleMax cells.
func (v *goalsView) rows(c goalColumns, titleMax int) []string {
	waiting := map[string]bool{}
	for _, it := range v.snap.Needs {
		waiting[it.GoalID] = true
	}
	var rows []string
	for i, g := range v.snap.Goals {
		mark := "  "
		if i == v.cursor {
			mark = "> "
		}
		need := " "
		if waiting[g.ID] {
			need = needsMark
		}
		done, total := goalProgress(v.snap.Tasks[g.ID])
		repo := ""
		if c.repo > 0 {
			name := repoName(g.Repo.Root)
			repo = name + strings.Repeat(" ", c.repo-lipgloss.Width(name)+1)
		}
		shown, _ := shownStatus(v.snap, g)
		cell := goalStatusCell(shown)
		pad := strings.Repeat(" ", max(0, c.status-lipgloss.Width(cell)))
		rows = append(rows, fmt.Sprintf("%s%-*s %s%s%s %s %-*s %*s %s %s", mark, c.id, g.ID, repo,
			graph.PaintStatus(cell, goalTaskStatus(shown), v.color), pad,
			progressBar(done, total), c.count, fmt.Sprintf("%d/%d", done, total),
			c.cost, fmt.Sprintf("$%.2f", v.snap.Spend[g.ID]), need,
			frameFitTitle(strx.OneLine(g.Title), titleMax)))
	}
	return rows
}

// rowWidth is the display width of the widest goal row when titles are capped at titleMax
// cells; zero without goals.
func (v *goalsView) rowWidth(titleMax int) int {
	w := 0
	for _, r := range v.rows(v.columns(), titleMax) {
		w = max(w, lipgloss.Width(r))
	}
	return w
}

// goalTaskStatus is the task status whose mark and colour a goal status shares: a goal not
// started yet looks pending, and a done one (its work is in review) looks published.
func goalTaskStatus(status string) string {
	switch status {
	case store.GoalDraft, store.GoalApproved:
		return "pending"
	case store.GoalDone:
		return "published"
	}
	return status // running, blocked and landed are task statuses too
}

// shownStatus returns the status shown for g: its stored status corrected by the live claims
// of its tasks and by a held run that serves it (see goalstatus.Shown).
func shownStatus(snap snapshot, g store.Goal) (status, reason string) {
	tasks := make([]store.Task, 0, len(snap.Tasks[g.ID]))
	for _, t := range snap.Tasks[g.ID] {
		tasks = append(tasks, t.Task)
	}
	_, served := runKeeps(snap.Runs, g.Repo.Root, g.ID)
	return goalstatus.Shown(g, tasks, snap.Claims, served)
}

// goalStatusCell is the text of the status column: the mark and the status name.
func goalStatusCell(status string) string {
	return graph.Mark(goalTaskStatus(status)) + " " + status
}

const (
	goalTitleMax = 40              // the most cells a title takes in a goal row
	goalIDMin    = 5               // the least width of the ID column
	goalCostMin  = len("$9999.99") // the least width of the cost column
)

// needsMark flags a goal that has Needs-you items.
const needsMark = "!"

// progressWidth is the number of cells of a goal's progress bar.
const progressWidth = 8

// goalProgress counts a goal's landed and verified tasks (done) and its tasks that are not
// dropped (total).
func goalProgress(tasks []goalTask) (done, total int) {
	for _, t := range tasks {
		switch t.Status {
		case store.TaskDropped:
			continue
		case store.TaskLanded, store.TaskVerified:
			done++
		}
		total++
	}
	return done, total
}

// progressBar draws done of total as a bar of progressWidth cells.
func progressBar(done, total int) string {
	filled := 0
	if total > 0 {
		filled = done * progressWidth / total
	}
	return "[" + strings.Repeat("█", filled) + strings.Repeat("░", progressWidth-filled) + "]"
}

// window keeps at most height of rows, scrolled so that row cursor is visible.
func window(rows []string, cursor, height int) string {
	height = max(1, height)
	start := 0
	if cursor >= height {
		start = cursor - height + 1
	}
	end := min(len(rows), start+height)
	return strings.Join(rows[start:end], "\n")
}

// clip keeps the first height lines of s, each cut to width; zero means no limit.
func clip(s string, width, height int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if height > 0 && len(lines) > height {
		lines = lines[:height]
	}
	for i, l := range lines {
		lines[i] = truncate(l, width)
	}
	return strings.Join(lines, "\n")
}
