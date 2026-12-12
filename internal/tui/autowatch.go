package tui

import (
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// The dashboard starts `mill keep --watch` (every goal) in a repository on its own when some
// unlanded goal of the repository has a published or verified task and no live watch covers
// it. A running scheduler (`mill run`, the holder of the run lock) covers every goal of its
// repository: it is the repository's watcher, so nothing starts while it runs. A watch it started that stops with an error is not started again before a backoff.
const (
	// autoWatchBackoff is the first wait after a failed watch; it doubles up to autoWatchMaxBackoff.
	autoWatchBackoff    = time.Minute
	autoWatchMaxBackoff = 15 * time.Minute
	// autoWatchGrace is how long a started watch may take to record itself before the
	// dashboard takes it for one that exited at once.
	autoWatchGrace = time.Minute
	// autoWatchStopFailed is the stop reason of a watch whose pass failed (internal/cli).
	autoWatchStopFailed = "pass failed"
)

// autoWatch is what the dashboard knows of the watch it started in one repository.
type autoWatch struct {
	pid       int       // the started process; 0 when none runs
	startedAt time.Time // when it was started
	recorded  bool      // its watch record was seen
	failures  int       // failed watches in a row
	err       string    // why the last one failed; "" when it did not
	retryAt   time.Time // no new watch starts before this after a failure
}

// autoWatchWait returns the wait after n failed watches in a row: 1m, 2m, 4m, ... up to 15m.
func autoWatchWait(n int) time.Duration {
	d := autoWatchBackoff
	for i := 1; i < n && d < autoWatchMaxBackoff; i++ {
		d *= 2
	}
	return min(d, autoWatchMaxBackoff)
}

// autoWatchArgs are the mill arguments of the watch the dashboard starts.
var autoWatchArgs = []string{"keep", "--watch"}

// autoWatches starts the watches of the repositories shown that need one (see autoWatch). It
// reads only the snapshot; the start is the only command it runs. It does nothing when the
// keeper watches could not be read.
func (m *Model) autoWatches(now time.Time) {
	if m.opts.AutoWatch == nil || m.snap.KeeperErr != nil {
		return
	}
	var roots []string
	watched := map[string][]string{} // goals to watch by repository root
	for _, g := range m.snap.Goals {
		if !slices.Contains(roots, g.Repo.Root) {
			roots = append(roots, g.Repo.Root)
		}
		if g.Status == store.GoalLanded {
			continue
		}
		if slices.ContainsFunc(m.snap.Tasks[g.ID], func(t goalTask) bool {
			return t.Status == store.TaskPublished || t.Status == store.TaskVerified
		}) {
			watched[g.Repo.Root] = append(watched[g.Repo.Root], g.ID)
		}
	}
	for _, root := range roots {
		m.autoWatchRepo(root, watched[root], now)
	}
}

// autoWatchRepo starts a watch in the repository at root ("" = the start repository) when one
// of goals has no live watch and none started by this dashboard runs or waits out a backoff.
func (m *Model) autoWatchRepo(root string, goals []string, now time.Time) {
	if len(goals) == 0 || repoGone(root) != nil {
		return
	}
	paths := m.repoPaths(root)
	covered, err := schedulerRuns(paths)
	if err != nil {
		m.status = fmt.Sprintf("auto watch %s: %v", repoName(paths.Root), err)
		return // a check that cannot decide starts nothing
	}
	if !covered {
		covered = !slices.ContainsFunc(goals, func(g string) bool {
			w, ok := store.WatchForGoal(m.snap.Keeper, paths.Root, g)
			return !ok || !w.Live
		})
	}
	st := m.autos[root]
	if st != nil && st.pid != 0 {
		m.autoWatchCheck(st, paths.Root, covered, now)
	}
	if covered || (st != nil && (st.pid != 0 || now.Before(st.retryAt))) {
		return
	}
	on, err := m.opts.AutoWatch(paths.Root)
	if err != nil {
		m.status = fmt.Sprintf("auto watch %s: %v; press k to start a watch by hand", repoName(paths.Root), err)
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
	logPath := filepath.Join(paths.Runs, "keep-watch-"+now.UTC().Format("20060102-150405")+".log")
	pid, err := m.cmds.runner.StartDetached(paths.Root, slices.Clone(autoWatchArgs), logPath, store.OpOriginAuto)
	if err != nil {
		m.autoWatchFailed(st, fmt.Sprintf("could not start mill keep --watch: %v", err), now)
		m.status = fmt.Sprintf("auto watch %s: %s; retrying in %s", repoName(paths.Root), st.err, keeperDur(st.retryAt.Sub(now)))
		return
	}
	st.pid, st.startedAt, st.recorded = pid, now, false
	m.notice = fmt.Sprintf("started a watch for %s (pid %d)", repoName(paths.Root), pid)
	m.cmds.note("started mill keep --watch in %s in the background; log %s", paths.Root, shownLog(paths, logPath))
}

// schedulerRuns reports whether a scheduler (`mill run`) holds the run lock of the repository
// of paths; a lock held for one task (`mill task run`) watches nothing and does not count.
func schedulerRuns(paths project.Paths) (bool, error) {
	_, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return false, fmt.Errorf("check whether mill run watches it: %w", err)
	}
	return held && sc.Task == "", nil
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
// by a run that covers goal (its own `mill run goal`, or `mill run` of every goal), or held by
// another run. goal "" asks for every goal: only a run of every goal covers it. A holder that
// cannot be read is an error, never a free lock.
func runLockScope(paths project.Paths, goal string) (lockScope, error) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return lockScope{}, fmt.Errorf("cannot tell whether mill run holds the run lock: %w", err)
	}
	switch {
	case !held:
		return lockScope{state: lockFree}, nil
	case sc.Task == "" && (sc.Goal == "" || sc.Goal == goal):
		return lockScope{state: lockCovered, pid: pid, scope: sc}, nil
	}
	return lockScope{state: lockOther, pid: pid, scope: sc}, nil
}

// holderCmd names the command holding the lock: `mill run g99`, `mill task run g99/a` or
// `mill run`.
func (l lockScope) holderCmd() string {
	switch {
	case l.scope.Task != "":
		return "mill task run " + l.scope.Task
	case l.scope.Goal != "":
		return "mill run " + l.scope.Goal
	}
	return "mill run"
}

// what names what the holder runs: one goal, one task or every goal.
func (l lockScope) what() string {
	switch {
	case l.scope.Task != "":
		return l.scope.Task
	case l.scope.Goal != "":
		return l.scope.Goal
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

// autoWatchCheck follows the watch st started in the repository at root: live, it clears the
// failures; stopped with an error or exited without recording itself, it waits out a backoff
// before the next start; stopped otherwise, the next refresh may start one again. covered says
// another live watch covers the repository's goals: a watch that never recorded itself then
// most likely left it to that one ("already watched"), which is no failure.
func (m *Model) autoWatchCheck(st *autoWatch, root string, covered bool, now time.Time) {
	var w store.KeeperWatch
	found := false
	for _, x := range m.snap.Keeper {
		if x.RepoRoot == root && x.GoalID == "" && x.PID == st.pid {
			w, found = x, true
		}
	}
	switch {
	case !found && !st.recorded:
		if covered && now.Sub(st.startedAt) >= autoWatchGrace {
			st.pid = 0
		} else if now.Sub(st.startedAt) >= autoWatchGrace {
			m.autoWatchFailed(st, fmt.Sprintf("mill keep --watch (pid %d) exited without recording its watch; see .mill/runs/keep-watch-*.log", st.pid), now)
		}
	case !found:
		st.pid = 0 // another watch replaced its record
	case w.Live:
		st.recorded = true
		if w.PassError == "" && !w.PassEndedAt.IsZero() {
			st.failures, st.err = 0, ""
		}
	case w.PassError != "" || w.StopReason == autoWatchStopFailed:
		msg := w.PassError
		if msg == "" {
			msg = "mill keep --watch stopped: " + w.StopReason
		}
		m.autoWatchFailed(st, msg, now)
	case w.StoppedAt.IsZero():
		m.autoWatchFailed(st, fmt.Sprintf("mill keep --watch (pid %d) exited without stopping its watch", st.pid), now)
	default:
		st.pid = 0
	}
}

// autoWatchFailed records that the watch of st failed with msg at now and starts its backoff.
func (m *Model) autoWatchFailed(st *autoWatch, msg string, now time.Time) {
	st.pid = 0
	st.failures++
	st.err = msg
	st.retryAt = now.Add(autoWatchWait(st.failures))
}

// autoWatchLine returns the keeper line's note on the watch this dashboard started in the
// repository at root: why it failed and when the next one starts, or "".
func (m *Model) autoWatchLine(root string, now time.Time) string {
	st := m.autos[root]
	if st == nil || st.err == "" || st.pid != 0 {
		return ""
	}
	line := "⚠ keeper: the watch the dashboard started failed: " + st.err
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
