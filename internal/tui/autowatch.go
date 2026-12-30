package tui

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/joinrun"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// The dashboard starts `mill run` (every goal) in a repository on its own when some unlanded
// goal of the repository has a published or verified task and no run holds the run lock. A
// running scheduler (`mill run`, the holder of the run lock) covers every goal of its
// repository, so nothing starts while it runs. The run the dashboard started is judged by the
// run lock: once its pid holds the lock it is adopted. A run that exits without taking the lock,
// or releases it while goals are unlanded, is not started again before a backoff.
const (
	// autoWatchBackoff is the first wait after a failed run; it doubles up to autoWatchMaxBackoff.
	autoWatchBackoff    = time.Minute
	autoWatchMaxBackoff = 15 * time.Minute
	// autoWatchGrace is how long a started run may take to take the run lock before the
	// dashboard takes it for one that exited at once.
	autoWatchGrace = time.Minute
)

// autoWatch is what the dashboard knows of the run it started in one repository.
type autoWatch struct {
	pid       int       // the started process; 0 when none runs
	startedAt time.Time // when it was started
	recorded  bool      // it was seen holding the run lock (adopted)
	failures  int       // failed runs in a row
	err       string    // why the last one failed; "" when it did not
	retryAt   time.Time // no new run starts before this after a failure
}

// autoWatchWait returns the wait after n failed runs in a row: 1m, 2m, 4m, ... up to 15m.
func autoWatchWait(n int) time.Duration {
	d := autoWatchBackoff
	for i := 1; i < n && d < autoWatchMaxBackoff; i++ {
		d *= 2
	}
	return min(d, autoWatchMaxBackoff)
}

// autoWatchArgs are the mill arguments of the run the dashboard starts.
var autoWatchArgs = []string{"run"}

// autoWatches starts the runs of the repositories shown that need one (see autoWatch). It
// reads the snapshot and the run locks; the start is the only command it runs. It does nothing
// when the keeper watches could not be read.
func (m *Model) autoWatches(now time.Time) {
	if m.opts.AutoWatch == nil || m.snap.KeeperErr != nil {
		return
	}
	var roots []string
	watched := map[string][]string{} // goals to run by repository root
	for _, g := range m.snap.Goals {
		if !slices.Contains(roots, g.Repo.Root) {
			roots = append(roots, g.Repo.Root)
		}
		if g.Status == store.GoalLanded {
			continue
		}
		if slices.ContainsFunc(m.snap.Tasks[g.ID], func(t goalTask) bool {
			return store.IsPublished(t.Status) || t.Status == store.TaskVerified
		}) {
			watched[g.Repo.Root] = append(watched[g.Repo.Root], g.ID)
		}
	}
	for _, root := range roots {
		m.autoWatchRepo(root, watched[root], now)
	}
}

// autoWatchRepo starts `mill run` in the repository at root ("" = the start repository) when
// one of goals is unlanded with published or verified work, no run holds the run lock and none
// started by this dashboard runs or waits out a backoff.
func (m *Model) autoWatchRepo(root string, goals []string, now time.Time) {
	st := m.autos[root]
	if repoGone(root) != nil {
		return
	}
	if len(goals) == 0 {
		if st != nil && st.pid != 0 {
			m.autoWatchSettle(root, st, now)
		}
		return
	}
	paths := m.repoPaths(root)
	pid, covered, err := schedulerRuns(paths)
	if err != nil {
		m.status = fmt.Sprintf("auto start %s: %v", repoName(paths.Root), err)
		return // a check that cannot decide starts nothing
	}
	if st != nil && st.pid != 0 {
		m.autoWatchCheck(st, pid, covered, now)
	}
	if covered || (st != nil && (st.pid != 0 || now.Before(st.retryAt))) {
		return
	}
	on, err := m.opts.AutoWatch(paths.Root)
	if err != nil {
		m.status = fmt.Sprintf("auto start %s: %v; press k to start mill run by hand", repoName(paths.Root), err)
		return
	}
	if !on {
		return
	}
	if st == nil {
		st = &autoWatch{}
		if m.autos == nil {
			m.autos = map[string]*autoWatch{}
		}
		m.autos[root] = st
	}
	logPath := filepath.Join(paths.Runs, "run-auto-"+now.UTC().Format("20060102-150405")+".log")
	started, _, err := m.cmds.runner.StartDetached(paths.Root, slices.Clone(autoWatchArgs), logPath, store.OpOriginAuto)
	if err != nil {
		m.autoWatchFailed(st, fmt.Sprintf("could not start mill run: %v", err), now)
		m.status = fmt.Sprintf("auto start %s: %s; retrying in %s", repoName(paths.Root), st.err, keeperDur(st.retryAt.Sub(now)))
		return
	}
	st.pid, st.startedAt, st.recorded = started, now, false
	m.notice = fmt.Sprintf("started mill run for %s (pid %d)", repoName(paths.Root), started)
	m.cmds.note("started mill run in %s in the background; log %s", paths.Root, shownLog(paths, logPath))
}

// schedulerRuns returns the pid of the scheduler (`mill run`) that holds the run lock of the
// repository of paths, if one does; a lock held for one task (`mill task run`) runs no
// scheduler and does not count.
func schedulerRuns(paths project.Paths) (int, bool, error) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return 0, false, fmt.Errorf("check whether mill run holds the run lock: %w", err)
	}
	return pid, held && sc.Task == "", nil
}

// How the run lock of a repository relates to a goal (lockScope.state).
const (
	lockFree    = iota // nobody holds the lock
	lockCovered        // the holder runs the goal: its own run or one of every goal
	lockOther          // the holder runs another goal or a single task only
)

// lockScope is who holds the run lock of a repository, seen from one goal.
type lockScope struct {
	state int
	pid   int
	scope runlock.Scope
}

// runLockScope reads the holder of the run lock of paths and says whether it is free, held
// by a run that covers goal (its own `mill run goal`, a goal run goal joined, or `mill run` of
// every goal), or held by another run. goal "" asks for every goal: only a run of every goal covers it. A holder that
// cannot be read is an error, never a free lock.
func runLockScope(paths project.Paths, goal string) (lockScope, error) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return lockScope{}, fmt.Errorf("cannot tell whether mill run holds the run lock: %w", err)
	}
	switch {
	case !held:
		return lockScope{state: lockFree}, nil
	case sc.Covers(goal):
		return lockScope{state: lockCovered, pid: pid, scope: sc}, nil
	}
	return lockScope{state: lockOther, pid: pid, scope: sc}, nil
}

// holderCmd names the command holding the lock: `mill run g99 + g100`, `mill task run g99/a`
// or `mill run`.
func (l lockScope) holderCmd() string {
	return joinrun.HolderCmd(l.scope)
}

// what names what the holder runs: its goals, one task or every goal.
func (l lockScope) what() string {
	switch {
	case l.scope.Task != "":
		return l.scope.Task
	case l.scope.Goal != "":
		return strings.Join(l.scope.Goals(), ", ")
	}
	return "every goal"
}

// coveredLine says the holder already runs goal ("" for every goal).
func (l lockScope) coveredLine(goal string) string {
	if goal == "" {
		goal = "every goal"
	}
	return fmt.Sprintf("mill run (pid %d) already runs %s", l.pid, goal)
}

// otherLine says that the holder, which runs something else, keeps goal from starting, and
// what to do.
func (l lockScope) otherLine(goal string) string {
	return fmt.Sprintf("%s (pid %d) holds the run lock and runs only %s: %s starts when it ends, or stop it and press S to run every goal",
		l.holderCmd(), l.pid, l.what(), goal)
}

// autoWatchCheck follows the run st started: holderPid is the pid of the scheduler holding the
// run lock when held. Once st's pid holds it, the run is adopted. Before that, a run that has
// not taken the lock within autoWatchGrace is a failure, unless another scheduler holds it
// (that run covers the repository). An adopted run that no longer holds the lock while goals
// are unlanded is a failure too: autoWatchRepo calls this only for unlanded goals.
func (m *Model) autoWatchCheck(st *autoWatch, holderPid int, held bool, now time.Time) {
	switch {
	case held && holderPid == st.pid:
		st.recorded = true
		st.failures, st.err = 0, ""
	case held:
		st.pid = 0 // another run took the lock and covers the repository
	case st.recorded:
		m.autoWatchFailed(st, fmt.Sprintf("mill run (pid %d) released the run lock with goals unlanded; see .mill/runs/run-auto-*.log", st.pid), now)
	case now.Sub(st.startedAt) >= autoWatchGrace:
		m.autoWatchFailed(st, fmt.Sprintf("mill run (pid %d) exited without taking the run lock; see .mill/runs/run-auto-*.log", st.pid), now)
	}
}

// autoWatchSettle follows the run st started in the repository at root once no goal there has
// published or verified work left: a run that released the run lock (or never took it within
// autoWatchGrace) has nothing unlanded to run, so it is forgotten with no failure.
func (m *Model) autoWatchSettle(root string, st *autoWatch, now time.Time) {
	paths := m.repoPaths(root)
	pid, held, err := schedulerRuns(paths)
	if err != nil {
		m.status = fmt.Sprintf("auto start %s: %v", repoName(paths.Root), err)
		return // a check that cannot decide keeps what it knows
	}
	switch {
	case held && pid == st.pid:
		st.recorded = true
		st.failures, st.err = 0, ""
	case held, st.recorded, now.Sub(st.startedAt) >= autoWatchGrace:
		st.pid, st.recorded = 0, false
	}
}

// autoWatchFailed records that the run of st failed with msg at now and starts its backoff.
func (m *Model) autoWatchFailed(st *autoWatch, msg string, now time.Time) {
	st.pid = 0
	st.failures++
	st.err = msg
	st.retryAt = now.Add(autoWatchWait(st.failures))
}

// autoWatchLine returns the keeper line's note on the run this dashboard started in the
// repository at root: why it failed and when the next one starts, or "".
func (m *Model) autoWatchLine(root string, now time.Time) string {
	st := m.autos[root]
	if st == nil || st.err == "" || st.pid != 0 {
		return ""
	}
	line := "⚠ keeper: the mill run the dashboard started failed: " + st.err
	if now.Before(st.retryAt) {
		return line + "; next start in " + keeperDur(st.retryAt.Sub(now)) + " (k starts one now)"
	}
	return line
}

// shownLog is logPath relative to the repository of paths when it is inside it.
func shownLog(paths project.Paths, logPath string) string {
	if rel, err := filepath.Rel(paths.Root, logPath); err == nil {
		return rel
	}
	return logPath
}
