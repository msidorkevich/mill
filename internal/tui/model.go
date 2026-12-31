// Package tui implements `mill tui`, a one-screen dashboard over the store (Goals, Tasks and
// Needs you panes) with the task detail and review queue as overlays. It only reads
// the store; every change goes through a mill command started by a CommandRunner.
package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/waves"
)

// Store is the read-only part of the store the TUI polls. *store.Store satisfies it.
type Store interface {
	ListGoals(ctx context.Context) ([]store.Goal, error)
	GetGoal(ctx context.Context, id string) (store.Goal, error)
	GetTask(ctx context.Context, id string) (store.Task, error)
	RetryRequests(ctx context.Context) ([]store.RetryRequest, error)
	GoalTasks(ctx context.Context, goalID string) ([]store.Task, error)
	// TaskDeps stays for joinrun.Store and scheduler.NothingToRunReader; the full read does not use it.
	TaskDeps(ctx context.Context, taskID string) ([]string, error)
	// GoalTaskDeps, GoalAttemptStats and UsagesOfGoals are the reads a full read makes once
	// each, whatever the number of goals and tasks, for the goals it reads again (not the
	// finished, unchanged ones).
	GoalTaskDeps(ctx context.Context, goalIDs []string) (map[string][]string, error)
	GoalAttemptStats(ctx context.Context, goalIDs []string) (map[string]store.TaskAttemptStat, error)
	UsagesOfGoals(ctx context.Context, goalIDs []string) (map[string]budget.Usage, error)
	GoalTaskStamps(ctx context.Context) (map[string]store.GoalTaskStamp, error)
	ReviewTasks(ctx context.Context) ([]store.ReviewTask, error)
	RunningAttempts(ctx context.Context) ([]store.Attempt, error)
	RunningStages(ctx context.Context) ([]store.RunningStage, error)
	ClaimedTasks(ctx context.Context) (map[string]store.TaskClaim, error)
	Attempts(ctx context.Context, taskID string) ([]store.Attempt, error)
	GetBranch(ctx context.Context, taskID string) (store.Branch, error)
	LatestEvent(ctx context.Context, kind string) (store.Event, bool, error)
	KeeperWatches(ctx context.Context) ([]store.KeeperWatch, error)
	CommandQueue(ctx context.Context) ([]store.Command, error)
	// PlanRuns lists the planning runs that have not ended, with Live judged.
	PlanRuns(ctx context.Context) ([]store.PlanRun, error)
	RecentKeeperActions(ctx context.Context, goal string, limit int) ([]store.KeeperAction, error)
	// ApprovalWaitingReasons returns why each of the verified, approved tasks ids waits in the
	// approval queue; ids without a reason are left out.
	ApprovalWaitingReasons(ctx context.Context, ids []string) (map[string]string, error)
	// ChangeToken is a cheap token that moves whenever the store changes; each tick reads only
	// it and does the full read when it moved.
	ChangeToken(ctx context.Context) (int64, error)
	// RequestGoalRun records that the running goal-limited run runID take goal up (R while
	// such a run holds the run lock; see joinrun.Request).
	RequestGoalRun(ctx context.Context, goal, runID string) (store.GoalRunRequest, error)
}

// Options build a Model.
type Options struct {
	Store    Store
	Paths    project.Paths
	Runner   CommandRunner
	Now      func() time.Time             // defaults to time.Now
	Getenv   func(string) string          // defaults to os.Getenv (used by later views)
	LookPath func(string) (string, error) // defaults to exec.LookPath (used by later views)
	Edit     EditFunc                     // runs $EDITOR on a file; defaults to tea.ExecProcess
	// Herdr runs herdr with args and captures it; defaults to exec'ing herdr.
	Herdr func(ctx context.Context, args []string) (stdout, stderr string, code int, err error)
	// HostKind is the host mill selected for agent processes: "exec", "herdr" or "tmux". Outside
	// herdr, o opens the worktree in a tmux window when it is "tmux"; otherwise in a shell.
	HostKind string
	// HostErr is why no host could be selected, if so. The TUI still opens, shows the error in
	// the output panel, and o opens a shell.
	HostErr error
	// TmuxBin is the tmux binary (host.tmux_bin); "" = "tmux".
	TmuxBin string
	// Tmux runs tmux with args and captures it; defaults to exec'ing TmuxBin.
	Tmux func(ctx context.Context, args []string) (stdout, stderr string, code int, err error)
	// ShellCmd builds the interactive shell command for o outside herdr; defaults to exec.Command.
	ShellCmd func(shell, dir string) *exec.Cmd
	// TempDir holds the comment and spec files the review actions write; "" = os.TempDir().
	TempDir string
	// Needs lists the Needs-you items; nil shows none. It must only read.
	Needs func(ctx context.Context) ([]needs.Item, error)
	// Running lists what runs now and what waits (nowrun.Rows), for the Running now pane; nil
	// shows none. It is called when Needs is due. It must only read.
	Running func(ctx context.Context) ([]nowrun.Row, error)
	// Waves computes the merge order of a goal (waves.Compute); nil shows it as unavailable.
	// It must only read.
	Waves func(ctx context.Context, goalID string) (waves.Doc, error)
	// Planned lists the planned tasks of a draft goal's stored plan (planview.Planned); nil shows
	// none. The dashboard calls it when the goal is selected and when its stored plan changes. It
	// must only read.
	Planned func(ctx context.Context, goal store.Goal) ([]planview.Task, error)
	// PollInterval is how often the dashboard checks the store's change token; 0 = 1s. The
	// store and Needs are read again only when the token moved.
	PollInterval time.Duration
	// FullReadMin is the least time between two full reads that the change token alone
	// starts: a token that moves sooner is read at the first tick after FullReadMin passed.
	// Forced reads and the first read are never held back. 0 = no limit.
	FullReadMin time.Duration
	// NeedsRefresh is how often Needs is computed again although the store did not change (it
	// also depends on git and the forge); 0 = 30s.
	NeedsRefresh time.Duration
	// Renderer draws the pane frames; nil = lipgloss.DefaultRenderer().
	Renderer *lipgloss.Renderer
	// AutoWatch reports whether the dashboard starts `mill run` on its own in the
	// repository at root (its auto_watch config) when a goal there has published or verified
	// tasks and no run holds the run lock; nil never starts one.
	AutoWatch func(root string) (bool, error)
	// ShowClosed lists the landed and dropped goals in the Goals pane too (mill tui --all). Off,
	// they are left out of the snapshot, so neither their tasks nor their spend are read.
	ShowClosed bool
	// BinaryStale reports whether bin/mill is newer than the running binary; the dashboard
	// calls it on each full read and shows a header line when it is true or fails. nil checks
	// nothing. It must only read.
	BinaryStale func() (bool, error)
	// MissingHookEnv returns the names of the hook_env variables of the repository at root that
	// this process's environment does not set. The dashboard calls it on the first read and on
	// each full read, for Paths.Root and for each distinct repository root of the goals shown,
	// and warns in the header when a name is missing or the call fails. nil checks nothing. It
	// must only read.
	MissingHookEnv func(root string) ([]string, error)
	// SchemaCheck reports whether the database is still readable by this binary
	// (store.CheckSchema). The dashboard calls it on each refresh tick before any store read.
	// An error matching store.ErrSchemaNewer is fatal: the dashboard stops reading, shows the
	// message and quits (Model.Fatal returns it). Any other error is shown as a read error and
	// the dashboard keeps running. nil checks nothing. It must only read.
	SchemaCheck func(context.Context) error
}

// Overlays drawn over the dashboard.
const (
	overlayNone = iota
	overlayReview
	overlayDetail
	overlayMerge
	overlayGateLog
	overlayPRComments
)

// staleBinaryText is the header line of a dashboard that runs an older mill than bin/mill.
const staleBinaryText = "this dashboard runs an older mill than bin/mill; restart `mill tui`"

// hookEnvWarning is the header text for hook_env names missing from the dashboard's environment.
func hookEnvWarning(m hookEnvMissing) string {
	return fmt.Sprintf("hook_env names %s (%s), which this dashboard's environment does not set: runs started from this dashboard will fail; restart mill tui from a shell where it is set", strings.Join(m.Names, ", "), m.Repo)
}

// checkHookEnv asks opts.MissingHookEnv about the start repository and each distinct
// repository root of goals. It stops at the first error.
func checkHookEnv(opts Options, goals []store.Goal) ([]hookEnvMissing, error) {
	var out []hookEnvMissing
	seen := map[string]bool{}
	roots := []string{opts.Paths.Root}
	for _, g := range goals {
		roots = append(roots, g.Repo.Root)
	}
	for _, root := range roots {
		if root == "" || seen[root] {
			continue
		}
		seen[root] = true
		names, err := opts.MissingHookEnv(root)
		if err != nil {
			return nil, err
		}
		if len(names) > 0 {
			out = append(out, hookEnvMissing{Repo: root, Names: names})
		}
	}
	return out, nil
}

// defaultPollInterval is Options.PollInterval when it is 0.
const defaultPollInterval = time.Second

// defaultNeedsRefresh is Options.NeedsRefresh when it is 0.
const defaultNeedsRefresh = 30 * time.Second

// tickMsg triggers a store poll.
type tickMsg time.Time

// Model is the Bubble Tea model of `mill tui`.
type Model struct {
	opts  Options
	cmds  *commands
	acts  *taskActions
	goals *goalsView
	tasks *tasksPane
	needs *needsPane
	// running is the Running now pane.
	running *runningPane
	review  *reviewView
	detail  *detailView
	merge   *mergeOrderView
	// gateLog is the combined check's gate log shown in overlayGateLog.
	gateLog *gateLogView
	// prc is the comment list of a pr-comments Needs item, shown in overlayPRComments.
	prc    *prCommentsView
	focus  int // the focused pane: paneGoals, paneTasks, paneNeeds or paneRunning
	frames frameStyles
	// overlay is drawn instead of the dashboard; detailFrom is the overlay esc in the
	// detail returns to.
	overlay    int
	detailFrom int
	help       bool
	width      int
	height     int
	// status is the status line's message: why the last action key did not run. Cleared by
	// the next key.
	status string
	// notice is the status line's note on what the dashboard did on its own (a mill run it
	// started); status wins over it. Cleared by the next key.
	notice   string
	snap     snapshot
	quitting bool
	// fatal is the error that stopped the dashboard (a database schema newer than this mill);
	// the view shows it and the program quits.
	fatal error
	// token is the store's change token at the last full read; read says one succeeded.
	// needsAt is when Needs was last computed; fullAt when the store was last read in full.
	token   int64
	read    bool
	needsAt time.Time
	fullAt  time.Time
	// reading says a snapshot read is in flight; pendingForce says a forced read was asked
	// for meanwhile and starts once that read's snapshot is applied.
	reading      bool
	pendingForce bool
	// tornForced says a torn read already asked for its forced follow-up; a follow-up that
	// is torn again asks for none, so a goal Needs names but the store never lists does not
	// keep the dashboard reading. An untorn read clears it.
	tornForced bool
	// autos is what the dashboard knows of the mill runs it started, by repository root.
	autos map[string]*autoWatch
	// frame is the last frame View built and frameClock the elapsed times it showed (see
	// tasksPane.clock); reuseFrame says the last Update changed nothing it shows, so View
	// returns frame as it is.
	frame      string
	frameClock string
	reuseFrame bool
	// runExits are the dashboard-local Needs you items of the runs it started that failed, one
	// per goal ("" for `mill run` of every goal); listed before the items of Options.Needs.
	runExits []needs.Item
}

// New returns a Model. Call Init (tea.NewProgram does) to start polling.
func New(opts Options) *Model {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Getenv == nil {
		opts.Getenv = os.Getenv
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Edit == nil {
		opts.Edit = execEditor
	}
	if opts.Herdr == nil {
		opts.Herdr = execHerdr
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = defaultPollInterval
	}
	if opts.NeedsRefresh <= 0 {
		opts.NeedsRefresh = defaultNeedsRefresh
	}
	if opts.TmuxBin == "" {
		opts.TmuxBin = "tmux"
	}
	if opts.Tmux == nil {
		bin := opts.TmuxBin
		opts.Tmux = func(ctx context.Context, args []string) (string, string, int, error) {
			return runCapture(ctx, bin, args)
		}
	}
	if opts.ShellCmd == nil {
		opts.ShellCmd = func(shell, dir string) *exec.Cmd {
			c := exec.Command(shell)
			c.Dir = dir
			return c
		}
	}
	if opts.Renderer == nil {
		opts.Renderer = lipgloss.DefaultRenderer()
	}
	cmds := &commands{runner: opts.Runner}
	if opts.HostErr != nil {
		// Wrapped: the panel truncates long lines, which would cut off what to do next.
		text := lipgloss.NewStyle().Width(78).Render(fmt.Sprintf("no host selected (o opens a shell): %v", opts.HostErr))
		for _, l := range strings.Split(text, "\n") {
			cmds.note("%s", strings.TrimRight(l, " "))
		}
	}
	m := &Model{
		opts:    opts,
		cmds:    cmds,
		frames:  newFrameStyles(opts.Renderer),
		tasks:   newTasksPane(opts.Paths, opts.Getenv("NO_COLOR") == ""),
		needs:   &needsPane{color: opts.Getenv("NO_COLOR") == ""},
		running: &runningPane{},
		merge:   &mergeOrderView{},
		// Unread until readSnapshot clears it, so a redraw during the first read keeps
		// "loading goals" in every pane handed this snapshot.
		snap:   snapshot{Unread: true},
		width:  100,
		height: 30,
	}
	m.acts = newTaskActions(cmds, m.taskDir, opts.Getenv, opts.Edit, opts.TempDir)
	m.goals = newGoalsView(cmds, m.goalDir)
	m.goals.run = m.runGoal
	m.goals.toggleRun = m.toggleGoalRun
	m.goals.color = m.tasks.color
	m.tasks.auto = m.autoWatchLine
	m.tasks.read = opts.Planned
	m.review = newReviewView(m.acts)
	m.prc = newPRCommentsView(cmds, m.taskDir)
	m.detail = newDetailView(m.acts, opts.Store, func(task string) (project.Paths, error) {
		root := m.taskRoot(task)
		return m.repoPaths(root), repoGone(root)
	})
	m.detail.snap = func() snapshot { return m.snap }
	return m
}

func (m *Model) tick() tea.Cmd {
	return tea.Tick(m.opts.PollInterval, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// Fatal returns the error that stopped the dashboard, or nil: a database schema newer than
// this mill (store.ErrSchemaNewer).
func (m *Model) Fatal() error { return m.fatal }

// Init polls at once; handling that tick starts the next one, so only one tick chain runs.
func (m *Model) Init() tea.Cmd {
	return func() tea.Msg { return tickMsg(m.opts.Now()) }
}

// poll starts a full refresh: the store and Needs are read again whatever the change token
// says. While a read is in flight it only asks for one forced read after it.
func (m *Model) poll() tea.Cmd { return m.refresh(true) }

// refresh returns the command that reads the snapshot in the background; Update applies the
// snapshotMsg it returns. The read checks the store's change token and does the full read
// (read methods only) and Options.Needs only when the token moved, when force is set (a
// process finished) or before the first successful read; Needs and the keeper watches also
// when Options.NeedsRefresh passed. Otherwise only the snapshot's time advances, so elapsed
// times keep moving. A token that moved less than Options.FullReadMin after the last full read
// waits for the first tick after it; forced reads and the first read do not wait. It never
// takes the run lock or a task claim.
//
// At most one read is in flight. While one is, refresh starts none: an unforced one only
// advances the snapshot's time and re-renders the panes when that changes an elapsed time
// shown (see redrawDue); a forced one starts right after the
// in-flight snapshot is applied. A torn read (Needs named a goal its Goals lacked, see
// readSnapshot) also asks for one forced read after it is applied, unless it was itself
// that follow-up.
func (m *Model) refresh(force bool) tea.Cmd {
	now := m.opts.Now()
	if m.reading {
		if force {
			m.pendingForce = true
			return nil
		}
		m.snap.At = now
		if !m.redrawDue(now) {
			m.reuseFrame = true
			return nil
		}
		return m.render()
	}
	m.reading = true
	// Captured by value: the goroutine reads or writes no Model field.
	opts, prev, token, read, needsAt, fullAt := m.opts, m.snap, m.token, m.read, m.needsAt, m.fullAt
	return func() tea.Msg {
		return readSnapshot(context.Background(), opts, prev, token, read, needsAt, fullAt, force, now)
	}
}

// redrawDue says whether a snapshot whose data did not change but whose time is now must be
// drawn again: an overlay or the help is shown, a started command still runs (its output
// grows), or the Tasks pane shows an elapsed time that differs from the last frame's.
func (m *Model) redrawDue(now time.Time) bool {
	if m.frame == "" || m.help || m.overlay != overlayNone {
		return true
	}
	for _, e := range m.cmds.entries {
		if e.running() {
			return true
		}
	}
	return m.tasks.clock(now) != m.frameClock
}

// render hands the current snapshot to the panes again, so elapsed times move.
func (m *Model) render() tea.Cmd {
	cmds := []tea.Cmd{m.goals.Update(m.snap), m.review.Update(m.snap), m.detail.Update(m.snap)}
	m.needs.set(m.snap)
	m.syncGoal()
	return tea.Batch(cmds...)
}

// snapshotMsg is the outcome of readSnapshot: the next snapshot and what the Model must
// remember of the read that produced it.
type snapshotMsg struct {
	snap snapshot
	// token is the change token the read saw; read says it and the full read were good.
	token int64
	read  bool
	// full says the store was read (not just the snapshot's time advanced), at fullAt.
	full   bool
	fullAt time.Time
	// needsRan says KeeperWatches and Options.Needs were due and ran, at needsAt.
	needsRan bool
	needsAt  time.Time
	// torn says Options.Needs named a goal the Goals read before it lacked: the Goals were
	// read again, items still naming an unknown goal were dropped, and a forced read follows.
	torn bool
}

// readSnapshot reads the store's change token and does the full read and Options.Needs as
// refresh describes; fullAt is when the last full read ran. It takes every input by value, treats prev's maps and slices as
// read-only and reads or writes no Model field, so it can run off the Update goroutine.
//
// The snapshot it returns never has a Needs item with a non-empty GoalID missing from its
// Goals: when Options.Needs names an unknown goal (a goal created between the two reads), the
// Goals are read again, items that still name an unknown goal are dropped and msg.torn is set.
func readSnapshot(ctx context.Context, opts Options, prev snapshot, token int64, read bool, needsAt, fullAt time.Time, force bool, now time.Time) snapshotMsg {
	msg := snapshotMsg{token: token, read: read, needsAt: needsAt}
	full := force || !read
	tok, err := opts.Store.ChangeToken(ctx)
	if err != nil || tok != token {
		// A token that cannot be read decides nothing: read everything, but not sooner than
		// FullReadMin after the last full read. The token is not remembered, so the first tick
		// after FullReadMin reads it.
		full = full || now.Sub(fullAt) >= opts.FullReadMin
	}
	next := prev
	next.At = now
	if full {
		next.Err = nil
		readErr := readStore(ctx, opts, &next)
		if readErr != nil {
			next = prev
			next.At = now
			next.Err = readErr
		}
		next.Unread = false
		// Remember the token only when it and the read are good; otherwise read again next tick.
		msg.token, msg.read = tok, readErr == nil && err == nil
		if opts.BinaryStale != nil {
			next.BinaryStale, next.BinaryErr = opts.BinaryStale()
		}
		if opts.MissingHookEnv != nil {
			next.HookEnvMissing, next.HookEnvErr = checkHookEnv(opts, next.Goals)
		}
	}
	needsDue := full || now.Sub(needsAt) >= opts.NeedsRefresh
	if needsDue {
		// Liveness of a watch's process changes without a store change: read the watches
		// again at least every NeedsRefresh, so a dead watch shows as stopped.
		ws, err := opts.Store.KeeperWatches(ctx)
		next.KeeperErr = err
		if err == nil {
			next.Keeper = ws
		}
		work, err := opts.Store.CommandQueue(ctx)
		next.CommandErr = err
		if err == nil {
			next.Commands = work
		}
		next.KeeperActions, next.KeeperActionsErr = readKeeperActions(ctx, opts, next.Goals, prev.KeeperActions)
	}
	if needsDue && opts.Needs != nil {
		items, err := opts.Needs(ctx)
		next.NeedsErr = err
		if err == nil {
			next.Needs, next.Waiting = splitWaiting(items)
			if tornUnknown(next) {
				msg.torn = true
				next = tornReread(ctx, opts, prev, next, now, &msg)
			}
		}
	}
	if needsDue && opts.Running != nil {
		rows, err := opts.Running(ctx)
		next.RunningNowErr = err
		if err == nil {
			next.RunningNow = rows
		}
	}
	if tornUnknown(next) {
		// Also covers Needs kept from prev after Options.Needs failed.
		next.Needs = tornKnownOnly(next)
	}
	if needsDue {
		msg.needsRan, msg.needsAt = true, now
	}
	msg.snap, msg.full = next, full
	if full {
		msg.fullAt = now
	}
	return msg
}

// applySnapshot takes a readSnapshot result into the Model and hands the snapshot to every
// pane and overlay. It runs on the Update goroutine. A forced poll that arrived during the
// read, or a torn read (msg.torn), starts exactly one forced read right after the apply. A
// torn read that is itself the follow-up of a torn read asks for none.
//
// A snapshot that only advanced the time (no full read, Needs not due) and changes no elapsed
// time shown is not handed to the panes: View returns the last frame.
func (m *Model) applySnapshot(ctx context.Context, msg snapshotMsg) tea.Cmd {
	next := msg.snap
	m.token, m.read, m.needsAt = msg.token, msg.read, msg.needsAt
	if msg.full {
		m.fullAt = msg.fullAt
	}
	m.snap = next
	if !msg.full && !msg.needsRan && !m.redrawDue(next.At) {
		m.reading = false
		m.tornForced = false
		m.reuseFrame = true
		if m.pendingForce {
			m.pendingForce = false
			return m.refresh(true)
		}
		return nil
	}
	cmds := []tea.Cmd{m.goals.Update(next), m.review.Update(next), m.detail.Update(next)}
	m.needs.set(next)
	m.running.set(next)
	if m.overlay == overlayMerge && (msg.full || msg.needsRan) {
		m.merge.refresh(ctx, m.opts.Waves, mergeItems(next))
	}
	if m.overlay == overlayGateLog && m.gateLog != nil {
		m.gateLog.read()
	}
	if msg.full || msg.needsRan {
		m.autoWatches(next.At)
	}
	m.syncGoal()
	m.reading = false
	switch {
	case !msg.torn:
		m.tornForced = false
	case !m.tornForced:
		m.tornForced = true
		m.pendingForce = true
	}
	if m.pendingForce {
		m.pendingForce = false
		cmds = append(cmds, m.refresh(true))
	}
	return tea.Batch(cmds...)
}

// tornReread does the full read once more into a copy of next, after Options.Needs named
// a goal next lacked. On an error it keeps prev's store fields, sets Err and marks the read
// not good, like the first full read; the Needs and keeper fields of next are kept.
func tornReread(ctx context.Context, opts Options, prev, next snapshot, now time.Time, msg *snapshotMsg) snapshot {
	again := next
	again.Err = nil
	if err := readStore(ctx, opts, &again); err != nil {
		again = prev
		again.At = now
		again.Err = err
		again.Keeper, again.KeeperErr = next.Keeper, next.KeeperErr
		again.Commands, again.CommandErr = next.Commands, next.CommandErr
		again.KeeperActions, again.KeeperActionsErr = next.KeeperActions, next.KeeperActionsErr
		again.Needs, again.NeedsErr, again.Waiting = next.Needs, next.NeedsErr, next.Waiting
		msg.read = false
	}
	return again
}

// tornGoalIDs returns the ids of s.Goals.
func tornGoalIDs(s snapshot) map[string]bool {
	ids := make(map[string]bool, len(s.Goals))
	for _, g := range s.Goals {
		ids[g.ID] = true
	}
	return ids
}

// splitWaiting separates the waiting merge items (Kind merge, Info) from items: it returns the
// other items in a new slice and the waiting items by task id.
func splitWaiting(items []needs.Item) ([]needs.Item, map[string]needs.Item) {
	var rest []needs.Item
	var waiting map[string]needs.Item
	for _, it := range items {
		if it.Kind == needs.KindMerge && it.Info {
			if waiting == nil {
				waiting = map[string]needs.Item{}
			}
			waiting[it.TaskID] = it
			continue
		}
		rest = append(rest, it)
	}
	return rest, waiting
}

// tornUnknown reports whether a Needs item of s names a goal missing from s.Goals.
func tornUnknown(s snapshot) bool {
	ids := tornGoalIDs(s)
	for _, it := range s.Needs {
		if it.GoalID != "" && !ids[it.GoalID] {
			return true
		}
	}
	return false
}

// tornKnownOnly returns the Needs items of s that name no goal or a goal in s.Goals, in a new
// slice.
func tornKnownOnly(s snapshot) []needs.Item {
	ids := tornGoalIDs(s)
	var kept []needs.Item
	for _, it := range s.Needs {
		if it.GoalID == "" || ids[it.GoalID] {
			kept = append(kept, it)
		}
	}
	return kept
}

// syncGoal shows the selected goal's tasks in the Tasks pane.
func (m *Model) syncGoal() {
	g, _ := m.goals.selected()
	m.tasks.paths, m.tasks.root = m.repoPaths(g.Repo.Root), g.Repo.Root
	m.tasks.set(m.snap, g.ID)
}

// readStore does the full read into s, replacing its maps and slices with new ones: it never
// writes into those s held before, which may be shared with the Model's snapshot.
//
// A finished goal that did not change since the previous read (reusableGoal) and whose spend
// that read has keeps the previous snapshot's tasks and spend: neither its tasks nor their
// deps, attempt stats and usage are read again. The deps, attempt stats and usages of the
// other goals are read with one call each.
func readStore(ctx context.Context, opts Options, s *snapshot) error {
	goals, err := opts.Store.ListGoals(ctx)
	if err != nil {
		return err
	}
	slices.Reverse(goals) // newest first
	closedHidden := 0
	if !opts.ShowClosed {
		goals = slices.DeleteFunc(goals, func(g store.Goal) bool {
			closed := store.GoalClosed(g.Status)
			if closed {
				closedHidden++
			}
			return closed
		})
	}
	stamps, err := opts.Store.GoalTaskStamps(ctx)
	if err != nil {
		return err
	}
	prevGoals := map[string]store.Goal{}
	for _, g := range s.Goals {
		prevGoals[g.ID] = g
	}
	tasks := map[string][]goalTask{}
	spend := map[string]float64{}
	var fresh []string // the goals read again
	for _, g := range goals {
		pg, ok := prevGoals[g.ID]
		cost, spent := s.Spend[g.ID]
		if ok && spent && reusableGoal(g, pg, stamps[g.ID], s.goalStamps) {
			// Unchanged and finished: share the previous snapshot's slice; it is never written to.
			spend[g.ID] = cost
			if pts, ok := s.Tasks[g.ID]; ok {
				tasks[g.ID] = pts
			}
			continue
		}
		fresh = append(fresh, g.ID)
	}
	if len(fresh) > 0 {
		deps, err := opts.Store.GoalTaskDeps(ctx, fresh)
		if err != nil {
			return err
		}
		stats, err := opts.Store.GoalAttemptStats(ctx, fresh)
		if err != nil {
			return err
		}
		usages, err := opts.Store.UsagesOfGoals(ctx, fresh)
		if err != nil {
			return err
		}
		for _, id := range fresh {
			spend[id] = usages[id].CostUSD
			ts, err := opts.Store.GoalTasks(ctx, id)
			if err != nil {
				return err
			}
			for _, t := range ts {
				st := stats[t.ID]
				tasks[id] = append(tasks[id], goalTask{Task: t, Deps: deps[t.ID], Attempt: st.MaxN, Cost: st.Usage.CostUSD})
			}
		}
	}
	if err := readWaiting(ctx, opts, tasks); err != nil {
		return err
	}
	review, err := opts.Store.ReviewTasks(ctx)
	if err != nil {
		return err
	}
	running, err := opts.Store.RunningAttempts(ctx)
	if err != nil {
		return err
	}
	stages, err := opts.Store.RunningStages(ctx)
	if err != nil {
		return err
	}
	claims, err := opts.Store.ClaimedTasks(ctx)
	if err != nil {
		return err
	}
	combined, err := readCombined(ctx, opts.Store, claims)
	if err != nil {
		return err
	}
	s.Goals, s.Tasks, s.Review, s.Running, s.Stages, s.Spend = goals, tasks, review, running, stages, spend
	s.Claims, s.Combined = claims, combined
	s.goalStamps = stamps
	s.ClosedHidden = closedHidden
	s.Planning, s.PlanningErr = readPlanning(ctx, opts.Store)
	s.Runs, s.RunsErr = readRuns(opts.Paths.Root, goals)
	return nil
}

// readRuns reads the run lock of root and of each distinct repository root of goals. It returns
// the held runs that are not limited to one task, and the roots whose lock could not be read.
func readRuns(root string, goals []store.Goal) ([]runServes, []runReadErr) {
	var runs []runServes
	var errs []runReadErr
	seen := map[string]bool{}
	roots := []string{root}
	for _, g := range goals {
		roots = append(roots, g.Repo.Root)
	}
	for _, r := range roots {
		if r == "" || seen[r] {
			continue
		}
		seen[r] = true
		pid, sc, held, err := runlock.Holder(project.PathsAt(r).RunLock)
		if err != nil {
			errs = append(errs, runReadErr{Repo: r, Err: err})
			continue
		}
		if !held || sc.Task != "" {
			continue
		}
		runs = append(runs, runServes{Repo: r, PID: pid, Goals: sc.Goals(), Every: sc.Goal == "", Started: sc.Started, Stale: sc.Stale})
	}
	return runs, errs
}

// readPlanning returns the planning runs that are live. A failed read returns the error and no
// runs: the Goals pane then shows the error instead of stale runs.
func readPlanning(ctx context.Context, st Store) ([]store.PlanRun, error) {
	runs, err := st.PlanRuns(ctx)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(runs, func(r store.PlanRun) bool { return !r.Live }), nil
}

// reusableGoal says whether g, a goal of the new read, can keep the tasks of the previous
// snapshot: it is landed or dropped, and neither the goal (status, updated_at) nor its task
// stamp changed since the previous read. A goal without a recorded stamp is never reusable.
func reusableGoal(g, prev store.Goal, stamp store.GoalTaskStamp, prevStamps map[string]store.GoalTaskStamp) bool {
	if g.Status != store.GoalLanded && g.Status != store.TaskDropped {
		return false
	}
	old, ok := prevStamps[g.ID]
	return ok && prev.Status == g.Status && prev.UpdatedAt.Equal(g.UpdatedAt) && old == stamp
}

// readWaiting sets the waiting reason of every verified, approved task in tasks. It reads them
// for all goals, not just the selected one: selecting another goal does not read the store.
func readWaiting(ctx context.Context, opts Options, tasks map[string][]goalTask) error {
	var ids []string
	for _, ts := range tasks {
		for _, t := range ts {
			if t.Status == store.TaskVerified && t.Approved {
				ids = append(ids, t.ID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	reasons, err := opts.Store.ApprovalWaitingReasons(ctx, ids)
	if err != nil {
		return fmt.Errorf("read why approved tasks wait: %w", err)
	}
	for id, ts := range tasks {
		changed := false
		for _, t := range ts {
			if t.Waiting != reasons[t.ID] {
				changed = true
				break
			}
		}
		if !changed {
			continue
		}
		// ts may be shared with the previous snapshot: write into a copy.
		ts = slices.Clone(ts)
		for i := range ts {
			ts[i].Waiting = reasons[ts[i].ID]
		}
		tasks[id] = ts
	}
	return nil
}

// Update handles messages.
//
// Every message but a tick or snapshot that changes nothing shown makes View build the next
// frame anew.
func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.reuseFrame = false
	switch msg := msg.(type) {
	case tickMsg:
		if m.fatal != nil {
			return m, tea.Quit
		}
		if m.opts.SchemaCheck != nil {
			if err := m.opts.SchemaCheck(context.Background()); err != nil {
				if errors.Is(err, store.ErrSchemaNewer) {
					m.fatal = err
					return m, tea.Quit
				}
				// Shown like a read error; no store read this tick, and the next good check
				// reads in full again so the error clears.
				m.snap.Err = err
				m.snap.At = m.opts.Now()
				m.read = false
				return m, tea.Batch(m.render(), m.tick())
			}
		}
		starts := !m.reading
		cmd := m.refresh(false)
		if starts {
			m.reuseFrame = m.frame != "" // starting a read changes nothing shown
		}
		return m, tea.Batch(cmd, m.tick())
	case snapshotMsg:
		return m, m.applySnapshot(context.Background(), msg)
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		return m, nil
	case shellDoneMsg:
		if msg.err != nil {
			m.cmds.note("open worktree: the shell failed: %v", msg.err)
		}
		return m, m.poll()
	case procDoneMsg:
		m.cmds.finish(msg)
		m.retryRequestNotice(msg)
		cmds := []tea.Cmd{m.retryStartsRun(msg), m.poll(), m.detail.Update(msg)}
		if m.overlay == overlayPRComments {
			cmds = append(cmds, m.prc.Update(msg))
		}
		return m, tea.Batch(cmds...)
	case detachedExitMsg:
		m.runExited(msg)
		return m, m.poll()
	case openDetailMsg:
		if m.overlay != overlayDetail {
			m.detailFrom = m.overlay
		}
		m.overlay = overlayDetail
		return m, m.detail.Update(msg)
	case backToReviewMsg:
		m.overlay = m.detailFrom
		return m, nil
	case detailMsg:
		return m, m.detail.Update(msg)
	case prCommentsMsg:
		return m, m.prc.Update(msg)
	case editedMsg, retryReadyMsg:
		cmd, _ := m.acts.handle(msg)
		return m, cmd
	case tea.KeyMsg:
		return m, m.key(msg)
	}
	if m.goals.CapturingInput() {
		return m, m.goals.Update(msg)
	}
	cmd, _ := m.acts.handle(msg)
	return m, cmd
}

func (m *Model) key(msg tea.KeyMsg) tea.Cmd {
	if msg.Type == tea.KeyCtrlC {
		m.quitting = true
		return tea.Quit
	}
	if m.goals.CapturingInput() {
		cmd := m.goals.Update(msg)
		m.syncGoal()
		return cmd
	}
	if m.acts.capturing() {
		return m.acts.updateInput(msg)
	}
	m.status, m.notice = "", ""
	switch msg.String() {
	case "q":
		m.quitting = true
		return tea.Quit
	case "?":
		m.help = !m.help
		return nil
	case "p":
		m.pause()
		return nil
	}
	switch m.overlay {
	case overlayDetail:
		if msg.String() == "o" {
			return m.openWorktree(m.detail.SelectedTask())
		}
		return m.detail.Update(msg)
	case overlayPRComments:
		if msg.String() == "esc" {
			m.overlay = overlayNone
			return m.poll()
		}
		return m.prc.Update(msg)
	case overlayMerge, overlayGateLog:
		if msg.String() == "esc" {
			m.overlay = overlayNone
		}
		return nil
	case overlayReview:
		if msg.String() == "o" {
			return m.openWorktree(m.review.SelectedTask())
		}
		if msg.String() == "esc" {
			m.overlay = overlayNone
			return nil
		}
		return m.review.Update(msg)
	}
	switch msg.String() {
	case "tab", "right":
		m.focus = (m.focus + 1) % paneCount
		return nil
	case "shift+tab", "left":
		m.focus = (m.focus + paneCount - 1) % paneCount
		return nil
	case "v":
		m.overlay = overlayReview
		return nil
	case "w":
		m.openMergeOrder()
		return nil
	}
	key := msg.String()
	if key == "enter" && m.focus == paneGoals {
		key = "A" // enter on a goal approves its plan
	}
	if cmd, ok := m.action(key); ok {
		return cmd
	}
	switch m.focus {
	case paneTasks:
		return m.paneKey(m.tasks.SelectedTask(), m.tasks.move, msg)
	case paneNeeds:
		id, it := m.needs.selected()
		if it.Kind == needs.KindPRComments && id != "" && msg.String() == "enter" {
			m.overlay = overlayPRComments
			return m.prc.open(id)
		}
		if id == "" && it.GoalID != "" && msg.String() == "enter" {
			line := it.GoalID + " — " + it.What
			if it.Command != "" { // an informational item has none
				line += " (" + it.Command + ")"
			}
			m.cmds.note("%s", line)
			return nil
		}
		return m.paneKey(id, m.needs.move, msg)
	case paneRunning:
		if msg.String() == "enter" && m.running.SelectedTask() == "" {
			return nil // a repository command (or no row) has no task detail
		}
		return m.paneKey(m.running.SelectedTask(), m.running.move, msg)
	}
	cmd := m.goals.Update(msg)
	m.syncGoal()
	return cmd
}

// paneKey handles a key in a pane that lists tasks: up/down move and enter opens the task
// detail. Action keys never get here: Model.action handles them.
func (m *Model) paneKey(id string, move func(int), msg tea.KeyMsg) tea.Cmd {
	switch msg.String() {
	case "up":
		move(-1)
		return nil
	case "down":
		move(1)
		return nil
	case "enter":
		if id == "" {
			m.cmds.note("detail: no task selected")
			return nil
		}
		return func() tea.Msg { return openDetailMsg{task: id} }
	}
	return nil
}

// selectedTask returns the full id of the task the operator points at: the overlay's task,
// or the focused pane's selection.
func (m *Model) selectedTask() string {
	switch m.overlay {
	case overlayDetail:
		return m.detail.SelectedTask()
	case overlayReview:
		return m.review.SelectedTask()
	case overlayPRComments:
		return m.prc.SelectedTask()
	}
	switch m.focus {
	case paneTasks:
		return m.tasks.SelectedTask()
	case paneNeeds:
		return m.needs.SelectedTask()
	case paneRunning:
		return m.running.SelectedTask()
	}
	return ""
}

// pause interrupts the most recent still-running run or keep process this TUI started.
func (m *Model) pause() {
	e := m.cmds.latestRunning(func(args []string) bool {
		return len(args) > 0 && (args[0] == "run" || args[0] == "keep")
	})
	if e == nil {
		m.cmds.note("nothing to pause")
		return
	}
	m.cmds.interrupt(e, "pause")
}

var (
	activeTab = lipgloss.NewStyle().Bold(true).Reverse(true).Padding(0, 1)
	dim       = lipgloss.NewStyle().Faint(true)
)

const helpText = `Keys (actions act on the selection of the focused pane)
  Everywhere
    tab / shift-tab  move focus between the Goals, Tasks, Needs you and Running now panes (also → / ←)
    ↑ / ↓            move the selection in the focused pane
    v                open the review queue (esc returns)
    w                open the merge order of the selected goal's PRs (esc returns)
    p                pause: interrupt the latest retry run or keep started here
    S                run every goal (mill run) in the background in the selection's repository
                     (log .mill/runs/run.log); nothing starts while a run holds the run lock
    s                skip (not available: mill has no skip)
    ?                toggle this help
    q                quit
  Goals
    n                plan a new goal
    A / enter        approve the selected draft plan
    R                run the selected goal in the background (log .mill/runs/<goal>-run.log)
    k                run the goal in the background (mill run <goal>); press again to interrupt it
  Tasks
    enter            open the task detail (esc returns)
    a                approve the selected task (verified or published)
    c                request changes on the selected task ($EDITOR)
    x                reject the selected task
    r                retry the selected task (blocked, failed or sent back)
    b                grant the selected task one more attempt when its task budget blocks it
                     (mill task grant), and retry it
    o                open worktree
    l                show the log of its latest attempt (task detail)
    g                on the combined check row: show its newest gate log (esc returns)
    A                approve the plan of the shown goal (draft)
    k                run the shown goal in the background; press again to interrupt it
  Needs you
    enter            open the task detail; on a PR comments item, its comment list (esc returns)
    a c x r o l      act on the item's task, as in Tasks
    A                approve the plan of an "approve the plan" item
    R                run the goal of a "run the goal" or stuck item in the background
    m                run mill sync (merge items in Needs you)
    k                run the goal of a no-watch item in the background; press again to interrupt it
    H                re-run the publish hook of a "PR not opened" item (mill hook run)
    U                push the task of a "no CI run since the push" item again (mill task republish)
  Running now
    enter            open the task detail of the selected row (a repository command has none)
  PR comments list
    space            tick or untick the selected comment
    c                send the ticked comments back (mill review changes --comments)
    x                ignore the ticked comments (mill review comments --ignore)
  Task detail and review queue
    a c x r o l      act on the shown task; esc goes back
    b                in the task detail of a task its task budget blocks: grant budget
  An action the selection does not allow is refused on the status line with the reason.`

// View renders the TUI: the dashboard (which holds the output panel), or an overlay or help
// followed by the output panel; then the status line. After an Update that changed nothing
// shown it returns the last frame without building the panes.
func (m *Model) View() string {
	if m.fatal != nil {
		return m.fatal.Error() + "\n"
	}
	if m.quitting {
		return ""
	}
	if m.reuseFrame && m.frame != "" {
		m.reuseFrame = false // a later View without an Update builds the frame again
		return m.frame
	}
	m.frame = m.buildView()
	now := m.snap.At
	if now.IsZero() {
		now = m.opts.Now()
	}
	m.frameClock = m.tasks.clock(now)
	return m.frame
}

// buildView builds the frame View returns.
func (m *Model) buildView() string {
	panelH := max(3, m.height/4)
	bodyH := max(1, m.height-panelH-4)
	// The dashboard draws the output panel inside its body.
	dashboard := !m.help && m.overlay == overlayNone
	if dashboard {
		bodyH = max(1, m.height-3)
	}
	var header, body string
	switch {
	case m.help:
		header, body = activeTab.Render("Help"), helpText
	case m.overlay == overlayDetail:
		header, body = activeTab.Render("Task detail")+dim.Render("  esc back"), m.detail.View(m.width, bodyH)
	case m.overlay == overlayMerge:
		header, body = activeTab.Render("Merge order")+dim.Render("  esc back"), m.merge.View(m.width, bodyH)
	case m.overlay == overlayGateLog && m.gateLog != nil:
		header, body = activeTab.Render("Combined check gate log")+dim.Render("  esc back"), m.gateLog.View(m.width, bodyH)
	case m.overlay == overlayPRComments:
		header, body = activeTab.Render("PR comments")+dim.Render("  esc back"), m.prc.View(m.width, bodyH)
	case m.overlay == overlayReview:
		header, body = activeTab.Render("Review")+dim.Render("  esc back"), m.review.View(m.width, bodyH)
	default:
		header = dim.Render("mill  tab/←→ focus  ↑↓ select  enter detail  v review queue  w merge order")
		var errs, warns []string
		if m.snap.HookEnvErr != nil {
			errs = append(errs, "✗ "+strx.OneLine(fmt.Sprintf("checking hook_env failed: %v", m.snap.HookEnvErr)))
		}
		if m.snap.BinaryErr != nil {
			errs = append(errs, "✗ "+strx.OneLine(fmt.Sprintf("checking bin/mill failed: %v", m.snap.BinaryErr)))
		}
		for _, h := range m.snap.HookEnvMissing {
			warns = append(warns, hookEnvWarning(h))
		}
		if m.snap.BinaryStale {
			warns = append(warns, staleBinaryText)
		}
		for _, it := range m.snap.Needs {
			if it.Kind == needs.KindRunStale {
				warns = append(warns, strx.OneLine(it.What))
			}
		}
		switch {
		case len(errs) > 0:
			header = strings.Join(errs, "; ")
		case len(warns) > 0:
			header = strings.Join(warns, "; ")
		}
		top := ""
		if in := m.acts.inputView(); in != "" {
			top = strings.TrimRight(in, "\n") + "\n"
		}
		h := max(1, bodyH-strings.Count(top, "\n"))
		body = top + m.dashboard(m.width, h)
	}
	body = clip(body, m.width, bodyH)
	if n := strings.Count(body, "\n") + 1; n < bodyH {
		body += strings.Repeat("\n", bodyH-n)
	}
	var b strings.Builder
	b.WriteString(truncate(header, m.width) + "\n")
	b.WriteString(body + "\n")
	if !dashboard {
		b.WriteString(dim.Render(truncate("── output "+strings.Repeat("─", max(0, m.width-10)), m.width)) + "\n")
		b.WriteString(m.cmds.render(m.width, panelH) + "\n")
	}
	battery := batteryLine(m.snap.Needs)
	if h := hostLine(m.snap.Needs); h != "" {
		battery = h
	}
	if u := unreachableLine(m.snap.Needs); u != "" {
		battery = u
	}
	switch {
	case m.status != "":
		b.WriteString(truncate(strx.OneLine("✗ "+m.status), m.width) + "\n")
	case m.notice != "":
		b.WriteString(truncate(strx.OneLine(m.notice), m.width) + "\n")
	case battery != "":
		b.WriteString(truncate(strx.OneLine(battery), m.width) + "\n")
	}
	b.WriteString(dim.Render("? help  q quit"))
	return b.String()
}

// dashboard lays out the Goals, Tasks, Needs you, Running now and output panes into width x height.
func (m *Model) dashboard(width, height int) string {
	tasksTitle := "Tasks"
	if m.tasks.goal != "" {
		tasksTitle += " · " + m.tasks.goal
	}
	needsTitle := "Needs you"
	if n := len(m.needs.items); n > 0 {
		needsTitle += fmt.Sprintf(" (%d)", n)
	}
	now := m.snap.At
	if now.IsZero() {
		now = m.opts.Now()
	}
	panes := []pane{
		{title: "Goals", body: m.goals.View},
		{title: tasksTitle, body: func(w, h int) string { return m.tasks.View(w, h, now) }},
		{title: needsTitle, body: m.needs.View},
		{title: fmt.Sprintf("Running now (%d)", len(m.running.rows)), body: func(w, h int) string { return m.running.View(w, h, now) }},
	}
	if width >= sideBySideWidth {
		// The widest line of goalsView.View: its goal rows, the line shown without goals, and
		// a store error.
		goalsWidth := func(titleMax int) int {
			w := m.goals.rowWidth(titleMax)
			if len(m.goals.snap.Goals) == 0 {
				w = max(lipgloss.Width(goalsLoadingText), lipgloss.Width(goalsNoneText),
					lipgloss.Width(goalsClosedHiddenText(m.goals.snap.ClosedHidden)))
			}
			if err := m.goals.snap.Err; err != nil {
				w = max(w, lipgloss.Width(fmt.Sprintf("✗ reading the store failed: %v", err)))
			}
			return w
		}
		return layoutWide(panes, m.cmds.render, goalsWidth, m.needs.rowCount(), m.focus, width, height, m.frames)
	}
	return layout(panes, m.cmds.render, m.focus, width, height, m.frames)
}
