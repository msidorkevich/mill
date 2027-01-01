package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/joinrun"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// actionVerbs names the dashboard's action keys in refusals and the help.
var actionVerbs = map[string]string{
	"a": "approve", "c": "changes", "x": "reject", "r": "retry", "o": "open worktree", "l": "log",
	"A": "approve plan", "m": "sync", "g": "gate log", "R": "run", needs.HookRunKey: "hook run",
	"k": "run goal", "S": "run every goal", "b": "grant budget", republishKey: "republish",
}

// republishKey is the TUI key that pushes a published task again (`mill task republish`) on a
// no-ci item: its CI run never started.
const republishKey = "U"

// budgetBlocked reports whether task id of status, blocked with clear, is blocked by its
// task budget, so the grant key (b) acts on it: `mill task grant` gives it one more attempt. A
// goal budget's block has the goal as its ref.
func budgetBlocked(id, status string, clear *store.BlockClear) bool {
	return status == store.TaskBlocked && clear != nil && clear.Kind == store.ClearBudget && clear.Ref == id
}

// selection is what the focused pane points at.
type selection struct {
	pane int
	// task is the full id of the selected task, "" when no task is selected.
	task string
	// known is false when the task's status could not be read from the last poll.
	known  bool
	status string
	// clear is what clears the blocked task, nil when nothing is recorded.
	clear *store.BlockClear
	// sentBack is true while the pending task waits after `mill review changes` sent it back.
	sentBack bool
	attempt  int // highest attempt number used (0 if none)
	// goal is the goal plan actions act on; ok is false when there is none.
	goal   store.Goal
	goalOK bool
	// loading is set while a read is in flight or pending, or when the selected Needs item names
	// a goal the snapshot lacks: the goal may just not be listed yet.
	loading bool
	// item is the selected Needs-you item, nil outside that pane or when it is empty.
	item *needs.Item
	// waiting is the waiting text of the selected task's PR when it is not safe to merge yet.
	waiting string
	// combined is set when the Tasks pane's combined check row is selected.
	combined bool
	// planned is the selected planned task of a draft goal (not created yet), nil otherwise.
	planned *planview.Task
}

// plannedOnly is the refusal of an action that needs a created task, on a planned one.
func plannedOnly(id string) string {
	return fmt.Sprintf("task %s is only planned, not created; approve the plan with A first", id)
}

// selection returns what the focused pane points at, with the task's state from the last poll.
func (m *Model) selection() selection {
	sel := selection{pane: m.focus}
	switch m.focus {
	case paneGoals:
		sel.goal, sel.goalOK = m.goals.selected()
	case paneTasks:
		sel.task = m.tasks.SelectedTask()
		sel.combined = m.tasks.combinedSelected()
		sel.planned = m.tasks.SelectedPlanned()
		sel.goal, sel.goalOK = m.findGoal(m.tasks.goal)
	case paneNeeds:
		id, it := m.needs.selected()
		if it.GoalID != "" || id != "" {
			sel.item = &it
			sel.task = id
			sel.goal, sel.goalOK = m.findGoal(it.GoalID)
		}
	}
	sel.loading = m.reading || m.pendingForce || (sel.item != nil && sel.item.GoalID != "" && !sel.goalOK)
	if sel.task != "" {
		sel.known, sel.status, sel.clear, sel.sentBack, sel.attempt = m.taskState(sel.task)
		sel.waiting = m.snap.Waiting[sel.task].What
	}
	return sel
}

func (m *Model) findGoal(id string) (store.Goal, bool) {
	for _, g := range m.snap.Goals {
		if g.ID == id {
			return g, true
		}
	}
	return store.Goal{}, false
}

// taskState looks the task up in the last poll: the goals' tasks, then the review queue (which
// also lists standalone tasks).
func (m *Model) taskState(id string) (known bool, status string, clear *store.BlockClear, sentBack bool, attempt int) {
	for _, ts := range m.snap.Tasks {
		for _, t := range ts {
			if t.ID == id {
				return true, t.Status, t.BlockClear, t.SentBack, t.Attempt
			}
		}
	}
	for _, t := range m.snap.Review {
		if t.ID == id {
			return true, t.Status, nil, false, t.Attempts
		}
	}
	return false, "", nil, false, 0
}

// loadingText is the refusal of an action on a goal the dashboard has not listed yet.
const loadingText = "the dashboard is still loading; try again in a moment"

// allowed reports whether the action key may act on sel; when not, why says why and what to do
// instead. target names what was selected ("" when nothing is).
func allowed(key string, sel selection) (ok bool, target, why string) {
	if key == "A" {
		if sel.item != nil && sel.item.Kind != needs.KindApprovePlan {
			return false, sel.item.GoalID, "the selected item is not a plan to approve; select an \"approve the plan\" item or the goal in Goals"
		}
		if !sel.goalOK {
			if sel.loading {
				return false, "", loadingText
			}
			return false, "", "no goal selected; select a goal in the Goals pane"
		}
		if sel.goal.Status != store.GoalDraft {
			return false, sel.goal.ID, fmt.Sprintf("goal is %s; only a draft plan can be approved", sel.goal.Status)
		}
		return true, sel.goal.ID, ""
	}
	if key == "m" && sel.waiting != "" {
		return false, sel.task, sel.waiting
	}
	if key == "m" || key == "S" {
		return true, "", ""
	}
	if key == "g" {
		if !sel.combined {
			return false, sel.task, "only the combined check row at the top of the Tasks pane has a gate log; select it"
		}
		return true, "", ""
	}
	if key == needs.HookRunKey {
		if sel.item == nil || sel.item.Kind != needs.KindHookFailed {
			return false, sel.task, "select a \"PR not opened\" item in Needs you"
		}
		return true, sel.item.TaskID, ""
	}
	if key == republishKey {
		if sel.item == nil || sel.item.Kind != needs.KindNoCI {
			return false, sel.task, "select a \"no CI run since the push\" item in Needs you"
		}
		return true, sel.item.TaskID, ""
	}
	if key == "R" {
		if sel.item != nil && sel.item.Kind != needs.KindRunGoal && sel.item.Kind != needs.KindRunStopped && sel.item.Kind != needs.KindStuck && sel.item.Kind != kindRunExited {
			return false, sel.item.GoalID, "the selected item is not a goal to run; select a \"run the goal\" or stuck item, or the goal in Goals"
		}
		if !sel.goalOK {
			if sel.loading {
				return false, "", loadingText
			}
			return false, "", "no goal selected"
		}
		return true, sel.goal.ID, ""
	}
	if key == "k" {
		if sel.item != nil && sel.item.Kind != needs.KindNoWatch {
			return false, sel.item.GoalID, "the selected item is not a goal without a watch; select a no-watch item or the goal in Goals"
		}
		if !sel.goalOK {
			if sel.loading {
				return false, "", loadingText
			}
			return false, "", "no goal selected; select a no-watch item or the goal in Goals"
		}
		return true, sel.goal.ID, ""
	}
	if sel.planned != nil {
		return false, sel.planned.ID, plannedOnly(sel.planned.ID)
	}
	if sel.task == "" {
		switch {
		case sel.item != nil && sel.item.Kind == needs.KindApprovePlan:
			return false, sel.item.GoalID, "the item is a plan, not a task; press A to approve the plan"
		case sel.pane == paneGoals:
			return false, "", "no task selected; select a task in the Tasks or Needs you pane (A approves a plan)"
		}
		return false, "", "no task selected; select a task in the Tasks or Needs you pane"
	}
	if !sel.known {
		return false, sel.task, "its status is not known yet; wait for the next refresh"
	}
	state := "task is " + sel.status
	switch key {
	case "a", "c", "x":
		switch {
		case sel.status == store.TaskVerified, store.IsPublished(sel.status):
			return true, sel.task, ""
		case sel.status == store.TaskRunning:
			return false, sel.task, state + "; wait for it to be verified"
		case sel.status == store.TaskPending:
			return false, sel.task, state + "; it has to run and be verified first"
		case sel.status == store.TaskBlocked, sel.status == store.TaskFailed:
			return false, sel.task, state + "; retry it (r) or drop it first"
		case sel.status == store.TaskLanded:
			return false, sel.task, state + "; it is already on the base branch"
		case sel.status == store.TaskDropped:
			return false, sel.task, state + "; it never runs again"
		}
		return false, sel.task, state + "; only a verified or published task can be reviewed"
	case "r":
		switch {
		case sel.status == store.TaskBlocked, sel.status == store.TaskFailed:
			return true, sel.task, ""
		case sel.status == store.TaskPending && sel.sentBack:
			return true, sel.task, ""
		case sel.status == store.TaskPending:
			return false, sel.task, state + "; it runs with the next run of its goal (R in Goals)"
		case sel.status == store.TaskRunning:
			return false, sel.task, state + "; wait for it to finish"
		case sel.status == store.TaskVerified, store.IsPublished(sel.status):
			return false, sel.task, state + "; review it instead (a approve, c changes, x reject)"
		}
		return false, sel.task, state + "; only a blocked, failed or sent-back task can be retried"
	case "b":
		if budgetBlocked(sel.task, sel.status, sel.clear) {
			return true, sel.task, ""
		}
		if sel.status == store.TaskBlocked {
			return false, sel.task, "task is blocked, but not by its task budget; retry it (r) or drop it"
		}
		return false, sel.task, state + "; only a task its task budget blocks can be granted budget"
	case "o":
		if sel.status == store.TaskPending && sel.attempt == 0 {
			return false, sel.task, "task has not run yet, so it has no worktree"
		}
		return true, sel.task, ""
	case "l":
		if sel.attempt == 0 {
			return false, sel.task, "task has no attempts yet, so there is no log"
		}
		return true, sel.task, ""
	}
	return false, sel.task, "unknown action"
}

// refuse puts the reason an action does not run on the status line.
func (m *Model) refuse(key, target, why string) {
	if target == "" {
		m.status = fmt.Sprintf("%s: %s", actionVerbs[key], why)
		return
	}
	m.status = fmt.Sprintf("%s %s: %s", actionVerbs[key], target, why)
}

// action runs the dashboard action key on the focused pane's selection, or refuses it on the
// status line. ok is false for keys that are not actions.
func (m *Model) action(key string) (cmd tea.Cmd, ok bool) {
	if key == "enter" && m.focus == paneTasks && m.overlay == overlayNone {
		if t := m.tasks.SelectedPlanned(); t != nil {
			m.detail.openPlanned(m.tasks.goal, *t)
			m.detailFrom = m.overlay
			m.overlay = overlayDetail
			return nil, true
		}
	}
	if _, isAction := actionVerbs[key]; !isAction {
		return nil, false
	}
	if key == "k" && m.focus == paneGoals {
		m.goals.loading = m.reading || m.pendingForce
		return nil, false // the Goals pane handles its own k
	}
	sel := m.selection()
	can, target, why := allowed(key, sel)
	if !can {
		m.refuse(key, target, why)
		return nil, true
	}
	switch key {
	case "A", "R":
		dir, ok := m.goalDir(actionVerbs[key], sel.goal)
		if !ok {
			return nil, true
		}
		if key == "A" {
			return m.cmds.start(dir, "plan", "approve", sel.goal.ID), true
		}
		return m.runGoal(dir, sel.goal.ID), true
	case "k":
		return m.toggleGoalRun(sel.goal), true
	case "S":
		return m.runEveryGoal(sel), true
	case "m":
		root := ""
		switch {
		case sel.item != nil && sel.item.Repo != "":
			root = sel.item.Repo
		case sel.goalOK:
			root = sel.goal.Repo.Root
		}
		dir, ok := m.actDir(actionVerbs[key], "", root)
		if !ok {
			return nil, true
		}
		return m.cmds.start(dir, "sync"), true
	case needs.HookRunKey:
		root := sel.item.Repo
		if root == "" {
			root = m.taskRoot(sel.item.TaskID)
		}
		dir, ok := m.actDir(actionVerbs[key], sel.item.TaskID, root)
		if !ok {
			return nil, true
		}
		return m.cmds.start(dir, "hook", "run", sel.item.TaskID), true
	case republishKey:
		root := sel.item.Repo
		if root == "" {
			root = m.taskRoot(sel.item.TaskID)
		}
		dir, ok := m.actDir(actionVerbs[key], sel.item.TaskID, root)
		if !ok {
			return nil, true
		}
		return m.cmds.start(dir, "task", "republish", sel.item.TaskID), true
	case "g":
		m.openGateLog()
		return nil, true
	case "b":
		return m.acts.grant(sel.task), true
	case "o":
		return tea.Batch(m.openWorktree(sel.task), m.poll()), true
	case "l":
		if _, ok := m.taskDir(actionVerbs[key], sel.task); !ok {
			return nil, true
		}
		m.detail.logOn = true
		id := sel.task
		return tea.Batch(m.poll(), func() tea.Msg { return openDetailMsg{task: id} }), true
	}
	if goal, _ := store.SplitTaskID(sel.task); key == "r" && goal != "" && sel.status == store.TaskPending {
		// A sent-back task is already pending: running its goal runs it with the findings.
		return m.acts.start(sel.task, "retry", "run", goal, "--retry-blocked"), true
	}
	cmd, _ = m.acts.key(sel.task, tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)})
	return cmd, true
}

// runGoal starts a detached run of goal in dir, or, while a goal-limited run holds the run
// lock, asks that run to take goal up (joinrun.Request, as `mill run <goal>` does). When
// nothing would start, the status line says why instead; nothing is started either when that
// cannot be told. It returns the command that waits for a started run's exit.
func (m *Model) runGoal(dir, goal string) tea.Cmd {
	o, err := joinrun.Request(context.Background(), m.opts.Store, project.PathsAt(dir), goal)
	if err != nil {
		m.refuse("R", goal, fmt.Sprintf("%v; nothing was started: press R to try again", err))
		return nil
	}
	lock := lockScope{pid: o.Pid, scope: o.Scope}
	switch o.Kind {
	case joinrun.Covered:
		m.notice = lock.coveredLine(goal)
	case joinrun.TaskHeld:
		m.notice = lock.otherLine(goal)
	case joinrun.Requested:
		m.notice = joinrun.RequestedLine(o, goal)
	case joinrun.Refused:
		m.refuse("R", goal, o.Reason)
	case joinrun.Ending:
		m.refuse("R", goal, joinrun.EndingLine(o, goal))
	default:
		stop, err := scheduler.NothingToRun(context.Background(), m.opts.Store, goal)
		switch {
		case err != nil:
			m.refuse("R", goal, fmt.Sprintf("cannot tell whether there is something to run: %v; press R to try again", err))
		case stop != nil:
			m.notice = stop.Line("press r on it to retry")
		default:
			line, started, wait := m.startRun(dir, goal)
			if !started {
				m.refuse("R", goal, line)
				return nil
			}
			if strings.Contains(line, "the previous run") {
				m.notice = line
			}
			return wait
		}
	}
	return nil
}

// runEveryGoal starts a detached `mill run` of every goal in the repository of the selected
// goal or task, or of the only repository the goals are in. While any run holds the run lock
// it starts nothing and says what holds it. It returns the command that waits for a started
// run's exit.
func (m *Model) runEveryGoal(sel selection) tea.Cmd {
	root, ok := m.everyGoalRoot(sel)
	if !ok {
		m.refuse("S", "", "the goals are in several repositories; select a goal or task of the repository to run")
		return nil
	}
	dir, ok := m.actDir(actionVerbs["S"], "", root)
	if !ok {
		return nil
	}
	lock, err := runLockScope(project.PathsAt(dir), "")
	switch {
	case err != nil:
		m.refuse("S", "", fmt.Sprintf("%v; nothing was started: press S to try again", err))
	case lock.state == lockCovered:
		m.notice = lock.coveredLine("")
	case lock.state == lockOther:
		m.notice = fmt.Sprintf("%s (pid %d) holds the run lock: stop it, or wait for it to end, then press S to run every goal", lock.holderCmd(), lock.pid)
	default:
		line, started, wait := m.startRun(dir, "")
		if !started {
			m.refuse("S", "", line)
			return nil
		}
		m.notice = line
		return wait
	}
	return nil
}

// kindRunExited is the kind of the dashboard-local Needs you item of a run it started that
// exited non-zero.
const kindRunExited = "run-exited"

// startRun starts a detached run of goal in dir ("" runs every goal) and, when it started,
// drops the goal's dashboard-local item of an earlier failed run. It returns runDetached's
// results.
func (m *Model) startRun(dir, goal string) (string, bool, tea.Cmd) {
	dead, isDead, deadErr := runlock.Dead(project.PathsAt(dir).RunLock)
	line, started, wait := m.cmds.runDetached(dir, goal)
	if !started {
		if isDead {
			line += fmt.Sprintf("; the previous run (pid %d) stopped at %s", dead.PID, dead.LastWrite.Format(deadTimeFormat))
		}
		return line, false, nil
	}
	m.dropRunExit(goal)
	switch {
	case deadErr != nil:
		line += fmt.Sprintf("; cannot tell whether the previous run stopped: %v", deadErr)
	case isDead:
		pid := 0
		if n := len(m.cmds.entries); n > 0 {
			pid = m.cmds.entries[n-1].pid
		}
		line = fmt.Sprintf("started %s (pid %d); the previous run (pid %d) stopped at %s",
			runName(goal), pid, dead.PID, dead.LastWrite.Format(deadTimeFormat))
	}
	return line, true, wait
}

// deadTimeFormat is how the notice shows when a dead run's lock file was last written.
const deadTimeFormat = "2006-01-02 15:04:05"

// dropRunExit removes the dashboard-local Needs you item of goal's failed run.
func (m *Model) dropRunExit(goal string) {
	n := len(m.runExits)
	m.runExits = slices.DeleteFunc(m.runExits, func(it needs.Item) bool { return it.GoalID == goal })
	if len(m.runExits) != n {
		m.needs.setLocal(m.runExits, m.snap)
	}
}

// runExited records the exit of a run the dashboard started. A run that failed puts its exit
// line on the status line and in the output panel and gets a dashboard-local Needs you item
// until the run is started again; exit 0 only marks the panel entry.
func (m *Model) runExited(msg detachedExitMsg) {
	if msg.code == 0 && msg.err == nil {
		m.cmds.finishDetached(msg, "")
		return
	}
	line := exitLine(msg)
	m.cmds.finishDetached(msg, line)
	m.status, m.notice = line, ""
	key := "R"
	if msg.goal == "" {
		key = "S"
	}
	m.runExits = slices.DeleteFunc(m.runExits, func(it needs.Item) bool { return it.GoalID == msg.goal })
	m.runExits = append(m.runExits, needs.Item{
		Kind:    kindRunExited,
		GoalID:  msg.goal,
		Title:   runName(msg.goal),
		What:    line + "; fix the cause and press " + key,
		Reason:  lastLogLine(msg.logPath),
		Command: runName(msg.goal),
		Key:     key,
	})
	m.needs.setLocal(m.runExits, m.snap)
}

// everyGoalRoot returns the repository S runs in: the selected task's or goal's, else the
// only repository of the listed goals ("" is the start repository). ok is false when nothing
// is selected and the goals are in several repositories.
func (m *Model) everyGoalRoot(sel selection) (root string, ok bool) {
	switch {
	case sel.item != nil && sel.item.Repo != "":
		return sel.item.Repo, true
	case sel.task != "":
		return m.taskRoot(sel.task), true
	case sel.goalOK:
		return sel.goal.Repo.Root, true
	}
	var roots []string
	for _, g := range m.snap.Goals {
		if !slices.Contains(roots, g.Repo.Root) {
			roots = append(roots, g.Repo.Root)
		}
	}
	switch len(roots) {
	case 0:
		return "", true
	case 1:
		return roots[0], true
	}
	return "", false
}

// retryStartsRun follows a finished `mill task retry <id>` of a goal task (r on a blocked or
// failed task) with a run of its goal, so the retried task runs without a second key: as R
// does (a running goal-limited run is asked to take the goal up), unless a scheduler that
// covers the goal already runs in the task's repository and picks the task up, or the retry
// failed or got a task held for a flaky gate back without running it again. The status line
// says what happened, in one line. It returns the command that waits for a started run's exit.
func (m *Model) retryStartsRun(msg procDoneMsg) tea.Cmd {
	var e *entry
	for _, x := range m.cmds.entries {
		if x.id == msg.id {
			e = x
		}
	}
	if e == nil || e.out == nil || len(e.args) != 3 || e.args[0] != "task" || e.args[1] != "retry" {
		return nil
	}
	id := e.args[2]
	goal, _ := store.SplitTaskID(id)
	if goal == "" || msg.code != 0 || msg.err != nil {
		return nil
	}
	for _, l := range strings.Split(e.out.String(), "\n") {
		if strings.HasPrefix(l, id+" is ") && strings.HasSuffix(l, " again: its gate passed.") {
			m.status, m.notice = "", l
			return nil
		}
	}
	dir, ok := m.taskDir("retry", id)
	if !ok {
		return nil
	}
	o, err := joinrun.Request(context.Background(), m.opts.Store, project.PathsAt(dir), goal)
	if err != nil {
		m.status, m.notice = fmt.Sprintf("retry %s: retried, but %v; no run was started: press R on %s to run it", id, err, goal), ""
		return nil
	}
	switch o.Kind {
	case joinrun.Requested:
		m.status, m.notice = "", "retried "+id+"; "+joinrun.RequestedLine(o, goal)
		return nil
	case joinrun.Refused:
		m.status, m.notice = "", "retried "+id+"; "+o.Reason
		return nil
	case joinrun.Ending:
		m.status, m.notice = fmt.Sprintf("retry %s: retried, but %s", id, joinrun.EndingLine(o, goal)), ""
		return nil
	case joinrun.Covered:
		m.status, m.notice = "", fmt.Sprintf("retried %s; the running mill run picks it up", id)
		return nil
	case joinrun.TaskHeld:
		m.status, m.notice = "", "retried "+id+"; "+lockScope{pid: o.Pid, scope: o.Scope}.otherLine(goal)
		return nil
	}
	stop, err := scheduler.NothingToRun(context.Background(), m.opts.Store, goal)
	switch {
	case err != nil:
		m.status, m.notice = fmt.Sprintf("retry %s: retried, but cannot tell whether %s has something to run: %v; press R on %s to run it", id, goal, err, goal), ""
	case stop != nil:
		m.status, m.notice = "", "retried "+id+"; "+stop.Line("press r on it to retry")
	default:
		line, started, wait := m.startRun(dir, goal)
		if !started {
			m.status, m.notice = fmt.Sprintf("retry %s: retried, but %s; press R on %s to try again", id, line, goal), ""
			return nil
		}
		m.status, m.notice = "", "retried "+id+"; "+line
		return wait
	}
	return nil
}

// retryRequestPrefix starts the line `mill run <goal> --retry-blocked` prints when a running
// scheduler takes the retry up instead.
const retryRequestPrefix = "retry requested: "

// retryRequestNotice puts the request line of a retry (r) that a running scheduler took up on
// the status line as a notice: the command succeeded, but the retry happens in that scheduler.
func (m *Model) retryRequestNotice(msg procDoneMsg) {
	if msg.code != 0 || msg.err != nil {
		return
	}
	for _, e := range m.cmds.entries {
		if e.id != msg.id || e.out == nil || len(e.args) < 2 || e.args[0] != "run" || e.args[len(e.args)-1] != "--retry-blocked" {
			continue
		}
		for _, l := range strings.Split(e.out.String(), "\n") {
			if strings.HasPrefix(l, retryRequestPrefix) {
				m.status, m.notice = "", l
				return
			}
		}
	}
}
