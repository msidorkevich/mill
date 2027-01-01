package tui

import (
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/store"
)

// view is a part of the TUI that takes keys: a pane or an overlay.
type view interface {
	// Update handles a key or a snapshot message and may return a command.
	Update(msg tea.Msg) tea.Cmd
	// View renders the tab into at most width x height cells.
	View(width, height int) string
	// SelectedTask returns the full id of the task under the cursor, or "".
	SelectedTask() string
}

// inputCapturer is implemented by a view while it takes text input: the model then forwards
// every key to it instead of handling global keys.
type inputCapturer interface {
	CapturingInput() bool
}

// snapshot is what one poll read from the store. Views receive it as a message.
type snapshot struct {
	At      time.Time
	Goals   []store.Goal
	Tasks   map[string][]goalTask // by goal id, in plan order
	Review  []store.ReviewTask
	Running []store.Attempt
	Stages  []store.RunningStage       // running tasks without a running attempt (gate, prepare, ...)
	Claims  map[string]store.TaskClaim // live claims of every process, by task id
	Spend   map[string]float64         // USD spent by goal id
	// Combined is the latest combined check.
	Combined combinedCheck
	Err      error // the poll failed; the other fields keep the previous values
	// Needs are the Needs-you items; NeedsErr is why the last read of them failed (Needs then
	// keeps the previous items).
	Needs    []needs.Item
	NeedsErr error
	// Waiting is the informational merge item of each task whose PR is not safe to merge yet
	// (its What is the waiting text, e.g. "waiting: CI running at a807cbcd"), by full task id.
	// Those items are not in Needs.
	Waiting map[string]needs.Item
	// RunningNow are the Running now rows (Options.Running), read when Needs is due;
	// RunningNowErr is why the last read failed (RunningNow then keeps the previous rows).
	// Running above is the running attempts.
	RunningNow    []nowrun.Row
	RunningNowErr error
	// Keeper are the keeper watches, read on each full read and at least every NeedsRefresh;
	// KeeperErr is why the last read of them failed (Keeper then keeps the previous watches).
	Keeper    []store.KeeperWatch
	KeeperErr error
	// Commands are the queued and running keeper work items, read with the watches;
	// CommandErr is why the last read failed (Commands then keeps the previous items).
	Commands   []store.Command
	CommandErr error
	// KeeperActions are the recent keeper actions of each goal, newest first, by goal id, read
	// with the watches; KeeperActionsErr is why the last read failed (KeeperActions then keeps
	// the previous actions).
	KeeperActions    map[string][]store.KeeperAction
	KeeperActionsErr error
	// BinaryStale says bin/mill is newer than the running binary; BinaryErr is why checking
	// failed.
	BinaryStale bool
	BinaryErr   error
	// HookEnvMissing lists the repositories whose hook_env names are missing from the
	// dashboard's environment; HookEnvErr is why checking failed.
	HookEnvMissing []hookEnvMissing
	HookEnvErr     error
	// Planning are the live planning runs, read on each full read; PlanningErr is why that
	// read failed (Planning is then empty).
	Planning    []store.PlanRun
	PlanningErr error
	// Runs are the held run locks not limited to one task, one per repository root (the start
	// repository and the roots of the goals shown), read on each full read; RunsErr holds the
	// roots whose lock could not be read.
	Runs    []runServes
	RunsErr []runReadErr
	// goalStamps are the task stamps of the last full read, by goal id; the next read compares
	// them to decide which landed or dropped goals keep their tasks.
	goalStamps map[string]store.GoalTaskStamp
	// ClosedHidden counts the closed (landed, dropped) goals the last read left out because
	// Options.ShowClosed is off.
	ClosedHidden int
	// Unread is true until the first poll has finished (a failed one included).
	Unread bool
}

// runServes is a held run lock: the run of pid in repository Repo serves Goals, or every goal
// when Every is set. Stale is why the run was marked stale, empty when it was not.
type runServes struct {
	Repo    string
	PID     int
	Goals   []string
	Every   bool
	Started time.Time
	Stale   string
}

// runReadErr is why the run lock of repository Repo could not be read.
type runReadErr struct {
	Repo string
	Err  error
}

// goalTask is a goal's task with its dependencies (full task ids).
type goalTask struct {
	store.Task
	Deps    []string
	Attempt int     // highest attempt number used (0 if none)
	Cost    float64 // USD spent by all attempts
	// Waiting is the text of what the task waits on (internal/waits); "" if nothing. WaitDead
	// says nothing will end that wait. rowWaiting says whether it is shown.
	Waiting  string
	WaitDead bool
}

// batteryLine is the battery decision that caps or holds work, as the status line shows it: the
// What of the battery item among items; "" when there is none.
func batteryLine(items []needs.Item) string {
	for _, it := range items {
		if it.Kind == needs.KindBattery {
			return it.What
		}
	}
	return ""
}

// unreachableLine is the What of the unreachable item among items, as the status line shows it;
// "" when there is none.
func unreachableLine(items []needs.Item) string {
	for _, it := range items {
		if it.Kind == needs.KindUnreachable {
			return it.What
		}
	}
	return ""
}

// hostLine is the What of the host item among items, as the status line shows it; "" when
// there is none.
func hostLine(items []needs.Item) string {
	for _, it := range items {
		if it.Kind == needs.KindHost {
			return it.What
		}
	}
	return ""
}

// placeholder is a view that later tasks replace.
type placeholder struct{ title string }

func (p *placeholder) Update(tea.Msg) tea.Cmd { return nil }
func (p *placeholder) View(width, height int) string {
	return p.title + "\n\ncoming soon"
}
func (p *placeholder) SelectedTask() string { return "" }

// clock returns every elapsed time and countdown the pane shows at now, joined: the keeper
// lines, the combined check row and the steps of the selected goal's running and claimed
// tasks. Two frames whose clocks are equal show the same times.
func (p *tasksPane) clock(now time.Time) string {
	if p.goal == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString(p.keeperHeader(now))
	if p.combined {
		b.WriteString(p.snap.Combined.row(now) + "\n")
	}
	for _, a := range p.snap.Running {
		if _, ok := p.tasks[a.TaskID]; ok {
			b.WriteString(a.TaskID + " " + fmtElapsed(now.Sub(a.StartedAt)) + "\n")
		}
	}
	for _, r := range p.snap.Stages {
		if _, ok := p.tasks[r.TaskID]; ok {
			b.WriteString(r.TaskID + " " + fmtElapsed(now.Sub(r.Since)) + "\n")
		}
	}
	for id, c := range p.snap.Claims {
		if _, ok := p.tasks[id]; ok {
			b.WriteString(id + " " + fmtElapsed(now.Sub(c.ActivitySince)) + " " + fmtElapsed(now.Sub(c.ClaimedAt)) + "\n")
		}
	}
	return b.String()
}

// hookEnvMissing is the hook_env names of the repository at Repo that the environment lacks.
type hookEnvMissing struct {
	Repo  string
	Names []string
}
