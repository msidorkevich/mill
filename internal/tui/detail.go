package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// backToReviewMsg asks the model to close the detail and show what it was opened from.
type backToReviewMsg struct{}

// taskShow is the part of `mill task show --json` the detail view shows.
type taskShow struct {
	Task     store.Task      `json:"task"`
	Attempts []store.Attempt `json:"attempts"`
	Usage    budget.Usage    `json:"usage"`
}

// reviewShow is the part of `mill review show --json` the detail view shows.
type reviewShow struct {
	Verdict  *prompt.VerifierOutput `json:"verdict"`
	Gate     *gate.Result           `json:"gate"`
	Approval string                 `json:"approval"`
	Waiting  string                 `json:"waiting"`
}

// detailMsg carries what one refresh read through the CLI. Each *Err holds the failure (with
// the CLI's stderr) of its capture.
type detailMsg struct {
	seq       int
	task      string
	show      taskShow
	showErr   string
	review    reviewShow
	reviewErr string
	diff      string
	diffErr   string
}

// detailView shows one task: spec, review state, diff and optionally its agent's log.
type detailView struct {
	acts  *taskActions
	store Store
	// repo returns the paths of the task's repository, and why it cannot be used when it is gone.
	repo func(task string) (project.Paths, error)
	// snap returns the latest snapshot, for what mill does with the task now.
	snap   func() snapshot
	task   string
	seq    int
	data   *detailMsg // nil until the first refresh of task arrives
	vp     viewport.Model
	logOn  bool
	logs   []string
	logErr string
	// planned is the planned (not created) task shown instead of a task; nil otherwise.
	planned     *planview.Task
	plannedGoal string
}

func newDetailView(acts *taskActions, s Store, repo func(string) (project.Paths, error)) *detailView {
	return &detailView{acts: acts, store: s, repo: repo, vp: viewport.New(80, 10)}
}

func (v *detailView) CapturingInput() bool { return v.acts.capturing() }

func (v *detailView) SelectedTask() string {
	if v.planned != nil {
		return ""
	}
	return v.task
}

// openPlanned shows the planned task t of draft goal goal.
func (v *detailView) openPlanned(goal string, t planview.Task) {
	v.planned, v.plannedGoal = &t, goal
	v.task, v.data, v.logs, v.logErr, v.logOn = "", nil, nil, "", false
	v.vp.SetContent("")
	v.vp.GotoTop()
}

// updatePlannedKey handles a key while a planned task is shown: esc closes the detail and
// every action says the task is only planned.
func (v *detailView) updatePlannedKey(msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "esc":
		return func() tea.Msg { return backToReviewMsg{} }
	case "a", "c", "x", "r", "b", "l", "o":
		v.acts.cmds.note("%s", plannedOnly(v.planned.ID))
	case "up":
		v.vp.ScrollUp(1)
	case "down":
		v.vp.ScrollDown(1)
	case "pgup":
		v.vp.PageUp()
	case "pgdown":
		v.vp.PageDown()
	}
	return nil
}

func (v *detailView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case openDetailMsg:
		v.planned = nil
		if msg.task != v.task {
			v.task, v.data, v.logs, v.logErr = msg.task, nil, nil, ""
			v.vp.SetContent("")
			v.vp.GotoTop()
		}
		if v.logOn {
			v.readLog()
		}
		return v.refresh()
	case snapshot:
		if v.logOn {
			v.readLog()
		}
		return nil
	case procDoneMsg:
		return v.refresh()
	case detailMsg:
		if msg.seq == v.seq && msg.task == v.task {
			v.data = &msg
			v.vp.SetContent(msg.diff)
		}
		return nil
	case tea.KeyMsg:
		if v.planned != nil {
			return v.updatePlannedKey(msg)
		}
		if v.acts.capturing() {
			return v.acts.updateInput(msg)
		}
		if cmd, ok := v.acts.key(v.task, msg); ok {
			return cmd
		}
		switch msg.String() {
		case "b":
			if v.budgetBlocked() {
				return v.acts.grant(v.task)
			}
			v.acts.cmds.note("grant budget %s: only a task its task budget blocks can be granted budget", v.task)
		case "esc":
			return func() tea.Msg { return backToReviewMsg{} }
		case "enter":
			return v.refresh()
		case "l":
			v.logOn = !v.logOn
			if v.logOn {
				v.readLog()
			}
		case "up":
			v.vp.ScrollUp(1)
		case "down":
			v.vp.ScrollDown(1)
		case "pgup":
			v.vp.PageUp()
		case "pgdown":
			v.vp.PageDown()
		}
		return nil
	}
	cmd, _ := v.acts.handle(msg)
	return cmd
}

// budgetBlocked reports whether the shown task, as last read, is blocked by its task budget.
func (v *detailView) budgetBlocked() bool {
	return v.data != nil && v.data.showErr == "" && budgetBlocked(v.task, v.data.show.Task.Status, v.data.show.Task.BlockClear)
}

// refresh returns the command that reads the task through the CLI.
func (v *detailView) refresh() tea.Cmd {
	if v.task == "" {
		return nil
	}
	v.seq++
	seq, id, r := v.seq, v.task, v.acts.cmds.runner
	paths, gone := v.repo(id)
	return func() tea.Msg {
		ctx := context.Background()
		m := detailMsg{seq: seq, task: id}
		if gone != nil {
			m.showErr, m.reviewErr, m.diffErr = gone.Error(), gone.Error(), gone.Error()
			return m
		}
		capture := func(dst any, args ...string) (string, string) {
			stdout, stderr, code, err := r.Capture(ctx, paths.Root, args)
			if msg := captureFailure(args, stderr, code, err); msg != "" {
				return "", msg
			}
			if dst != nil {
				if err := json.Unmarshal([]byte(stdout), dst); err != nil {
					return "", fmt.Sprintf("mill %s printed invalid JSON: %v", strings.Join(args, " "), err)
				}
			}
			return stdout, ""
		}
		_, m.showErr = capture(&m.show, "task", "show", id, "--json")
		_, m.reviewErr = capture(&m.review, "review", "show", id, "--json")
		m.diff, m.diffErr = capture(nil, "review", "show", id, "--diff")
		return m
	}
}

// readLog re-reads the actions of the task's latest attempt.
func (v *detailView) readLog() {
	v.logs, v.logErr = nil, ""
	if v.task == "" {
		return
	}
	atts, err := v.store.Attempts(context.Background(), v.task)
	if err != nil {
		v.logErr = fmt.Sprintf("reading the attempts of %s failed: %v", v.task, err)
		return
	}
	if len(atts) == 0 {
		v.logErr = v.task + " has no attempts yet"
		return
	}
	last := atts[len(atts)-1]
	if last.LogPath == "" {
		v.logErr = fmt.Sprintf("attempt %d of %s has no log yet", last.N, v.task)
		return
	}
	paths, gone := v.repo(v.task)
	if gone != nil {
		v.logErr = gone.Error()
		return
	}
	if v.logs, err = runner.Actions(inRepo(paths, last.LogPath)); err != nil {
		v.logErr = err.Error()
	}
}

func (v *detailView) View(width, height int) string {
	if v.planned != nil {
		return v.plannedView(width, height)
	}
	if v.task == "" {
		return "no task selected: pick one in the Tasks pane and press enter"
	}
	var b strings.Builder
	b.WriteString(v.acts.inputView())
	d := v.data
	if d == nil {
		fmt.Fprintf(&b, "%s: loading…\n", v.task)
		return clip(b.String(), width, height)
	}
	paths, _ := v.repo(v.task)
	repoLine := "repository: " + paths.Root + "\n"
	if d.showErr != "" {
		fmt.Fprintf(&b, "%s\n%s✗ %s\n", v.task, repoLine, d.showErr)
	} else {
		t := d.show.Task
		fmt.Fprintf(&b, "%s  %s  %s\n", t.ID, t.Status, t.Title)
		if t.Status == store.TaskDropped {
			reason := t.Reason
			if reason == "" {
				reason = "no reason given"
			}
			fmt.Fprintf(&b, "%s dropped: %s (it never runs again)\n", graph.Mark(t.Status), strx.OneLine(reason))
		}
		if t.Status == store.TaskBlocked {
			fmt.Fprintf(&b, "blocked: %s\n", v.blockClears(t))
		}
		b.WriteString(repoLine)
		v.writeNow(&b, paths, width)
		fmt.Fprintf(&b, "attempts: %d  cost: $%.2f\n", len(d.show.Attempts), d.show.Usage.CostUSD)
		b.WriteString("\nSpec:\n")
		for _, l := range strings.Split(strings.TrimRight(t.Spec.Spec, "\n"), "\n") {
			b.WriteString("  " + l + "\n")
		}
		b.WriteString("Acceptance:\n")
		for _, a := range t.Acceptance {
			b.WriteString("  - " + a + "\n")
		}
	}
	b.WriteString("\n")
	if d.reviewErr != "" {
		fmt.Fprintf(&b, "✗ %s\n", d.reviewErr)
	} else {
		writeReview(&b, d.review)
	}
	if v.logOn {
		fmt.Fprintf(&b, "\nLog of the latest attempt (l hides):\n")
		if v.logErr != "" {
			fmt.Fprintf(&b, "  ✗ %s\n", v.logErr)
		} else if len(v.logs) == 0 {
			b.WriteString("  no actions yet\n")
		}
		logs := v.logs
		if n := max(5, height/3); len(logs) > n {
			logs = logs[len(logs)-n:]
		}
		for _, l := range logs {
			b.WriteString("  " + l + "\n")
		}
	}
	if d.diffErr != "" {
		fmt.Fprintf(&b, "\nDiff:\n✗ %s\n", d.diffErr)
	} else {
		b.WriteString("\nDiff (↑/↓ pgup/pgdn scroll):\n")
	}
	keys := "enter refresh  esc back  a approve  c changes  x reject  r retry  l log"
	if v.budgetBlocked() {
		keys += "  b grant budget"
	}
	used := strings.Count(b.String(), "\n") + 1
	if d.diffErr == "" {
		v.vp.Width = max(1, width)
		v.vp.Height = max(3, height-used)
		v.vp.SetYOffset(v.vp.YOffset) // clamp after a resize
		b.WriteString(v.vp.View() + "\n")
	}
	b.WriteString(keys)
	return clip(b.String(), width, height)
}

// plannedView draws the planned task: what the plan says, as no task exists yet.
func (v *detailView) plannedView(width, height int) string {
	t := v.planned
	var b strings.Builder
	fmt.Fprintf(&b, "%s  planned (not created)  %s\n", t.ID, t.Title)
	fmt.Fprintf(&b, "goal: %s: the task is created when the plan is approved with A\n", v.plannedGoal)
	fmt.Fprintf(&b, "kind: %s  size: %s  complexity: %s\n", dash(t.Kind), dash(t.Size), dash(t.Complexity))
	if t.ComplexityReason != "" {
		fmt.Fprintf(&b, "complexity why: %s\n", strx.OneLine(t.ComplexityReason))
	}
	fmt.Fprintf(&b, "model: %s\n", dash(t.Model))
	if t.ModelWhy != "" {
		fmt.Fprintf(&b, "model why: %s\n", strx.OneLine(t.ModelWhy))
	}
	fmt.Fprintf(&b, "depends on: %s\n", dash(strings.Join(t.DependsOn, ", ")))
	est := "no estimate"
	if t.CostLowUSD != nil && t.CostHighUSD != nil {
		est = fmt.Sprintf("$%.2f-$%.2f", *t.CostLowUSD, *t.CostHighUSD)
		switch t.CostBasis {
		case "stats":
			est += fmt.Sprintf(" (from %d past tasks, mean $%.2f)", t.CostTasks, t.CostAvgUSD)
		case "budget":
			est += " (from budget limits)"
		}
	}
	fmt.Fprintf(&b, "estimate: %s\n", est)
	b.WriteString("\nSpec:\n")
	for _, l := range strings.Split(strings.TrimRight(t.Spec, "\n"), "\n") {
		b.WriteString("  " + l + "\n")
	}
	for _, sec := range []struct {
		name  string
		items []string
	}{{"Acceptance", t.Acceptance}, {"Owns", t.Owns}, {"Checks", t.Checks}} {
		b.WriteString(sec.name + ":\n")
		if len(sec.items) == 0 {
			b.WriteString("  -\n")
		}
		for _, it := range sec.items {
			b.WriteString("  - " + it + "\n")
		}
	}
	v.vp.Width = max(1, width)
	v.vp.Height = max(1, height-1)
	v.vp.SetContent(b.String())
	v.vp.SetYOffset(v.vp.YOffset) // clamp after a resize
	return clip(v.vp.View()+"\nesc back  ↑/↓ pgup/pgdn scroll  A (in the dashboard) approves the plan", width, height)
}

// dash returns s, or "-" when it is empty.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// blockClears says what clears blocked task t: the Clears of its needs item in the latest
// snapshot, else the condition derived from t alone.
func (v *detailView) blockClears(t store.Task) string {
	if v.snap != nil {
		for _, it := range v.snap().Needs {
			if it.TaskID == t.ID && it.Clears != "" {
				return it.Clears
			}
		}
	}
	return blockclear.Describe(blockclear.Of(t, store.Branch{}))
}

// writeNow renders, in full, what mill does with the task now: the move phase of its claim
// (with the newest gate log while it gates) and why a pending task does not start.
func (v *detailView) writeNow(b *strings.Builder, paths project.Paths, width int) {
	if v.snap == nil {
		return
	}
	snap := v.snap()
	line := func(s string) {
		b.WriteString(lipgloss.NewStyle().Width(max(1, width)).Render(s) + "\n")
	}
	if c := snap.Claims[v.task]; c.MovePhase != "" {
		line("now: " + c.MovePhase)
		if c.MovePhase == store.MovePhaseGating {
			line("  " + moveDetail(paths, c))
		}
	}
	for _, ts := range snap.Tasks {
		for _, t := range ts {
			if t.ID == v.task && t.Status == store.TaskPending && t.WaitReason != "" {
				line("waiting: " + t.WaitReason)
			}
		}
	}
}

// writeReview renders the last verdict, its findings and the last gate result.
func writeReview(b *strings.Builder, r reviewShow) {
	if r.Approval != "" {
		fmt.Fprintf(b, "approval: %s\n", r.Approval)
	}
	if r.Waiting != "" {
		fmt.Fprintf(b, "waiting: %s\n", r.Waiting)
	}
	if r.Verdict == nil {
		b.WriteString("last verdict: none\n")
	} else {
		fmt.Fprintf(b, "last verdict: %s: %s\n", r.Verdict.Verdict, strx.OneLine(r.Verdict.Summary))
		for _, f := range r.Verdict.Findings {
			b.WriteString("  - " + strx.OneLine(f.String()) + "\n")
		}
	}
	if r.Gate == nil {
		b.WriteString("last gate: none\n")
		return
	}
	status := "passed"
	if !r.Gate.Passed {
		status = "failed"
	}
	if r.Gate.Reason != "" {
		status += ": " + strx.OneLine(r.Gate.Reason)
	}
	fmt.Fprintf(b, "last gate: %s\n", status)
	for _, c := range r.Gate.Commands {
		mark := "✓"
		if !c.Passed() {
			mark = "✗"
		}
		line := fmt.Sprintf("  %s %s (exit %d)", mark, c.Cmd, c.Exit)
		if c.Error != "" {
			line += ": " + strx.OneLine(c.Error)
		}
		b.WriteString(line + "\n")
	}
}
