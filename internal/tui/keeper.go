package tui

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// warningStyle draws the ⚠ keeper line.
var warningStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("3"))

// keeperLine returns the Tasks pane's keeper line of goal (in the repository at root) at now,
// whether it is a warning, and whether the pane shows it: when a watch covers the goal or the
// goal has published tasks, or when the watches could not be read.
func keeperLine(snap snapshot, goal, root string, now time.Time) (line string, warn, shown bool) {
	if snap.KeeperErr != nil {
		return "✗ reading keeper watches failed: " + snap.KeeperErr.Error(), false, true
	}
	published := false
	for _, t := range snap.Tasks[goal] {
		if store.IsPublished(t.Status) {
			published = true
		}
	}
	w, ok := store.WatchForGoal(snap.Keeper, root, goal)
	if ok && !w.Live && watching(w) {
		w.Live = true
	}
	if r, held := schedulerWatch(snap.Keeper, root); held {
		if step := keeperStep(r, now); step != "" {
			return step, false, true
		}
		line = fmt.Sprintf("keeper: mill run (pid %d) is watching", r.PID)
		if last := lastPass(r); !last.IsZero() {
			line += "; last check " + keeperDur(now.Sub(last)) + " ago"
			switch {
			case r.NextPassAt.IsZero():
			case now.Before(r.NextPassAt):
				line += ", next check in " + keeperDur(r.NextPassAt.Sub(now))
			default:
				line += ", next check due"
			}
		}
		return line, false, true
	}
	if r, held := runKeeps(snap.Runs, root, goal); held {
		return fmt.Sprintf("keeper: mill run (pid %d) is watching", r.PID), false, true
	}
	if !ok && !published {
		return "", false, false
	}
	if ok && w.Live {
		if step := keeperStep(w, now); step != "" {
			return step, false, true
		}
	}
	switch {
	case ok && w.Live && w.PassRunning:
		return "keeper: pass running " + keeperDur(now.Sub(w.PassStartedAt)), false, true
	case ok && w.PassError != "" && !w.PassRunning:
		next := "press k to start a watch"
		if w.Live {
			next = "press k to restart it"
		}
		return "⚠ keeper: last pass failed: " + w.PassError + "; " + next, true, true
	case ok && w.Live && w.PassEndedAt.IsZero():
		return "keeper: watching, first pass starting", false, true
	case ok && w.Live:
		did := "last pass"
		if len(w.Actions) > 0 {
			did = strings.Join(w.Actions, ", ")
		}
		line = "keeper: " + did + " " + keeperDur(now.Sub(w.PassEndedAt)) + " ago"
		switch {
		case w.NextPassAt.IsZero():
		case now.Before(w.NextPassAt):
			line += ", next pass in " + keeperDur(w.NextPassAt.Sub(now))
		default:
			line += ", next pass due"
		}
		return line, false, true
	}
	line = "keeper: no watch running"
	if ok {
		if last := lastPass(w); !last.IsZero() {
			line += " (last pass " + keeperDur(now.Sub(last)) + " ago)"
		}
	}
	line += "; press k to start one"
	if published {
		return "⚠ " + line, true, true
	}
	return line, false, true
}

// keeperStep returns the keeper line of a live watch w in a step, such as "keeper: combined
// check, waiting on load (109.0 > 16) for 4m", or "" when w has no step.
func keeperStep(w store.KeeperWatch, now time.Time) string {
	if w.Step == "" {
		return ""
	}
	line := "keeper: " + w.Step
	if w.WaitsOn != "" {
		line += ", waiting on " + w.WaitsOn
	}
	if !w.StepSince.IsZero() {
		line += " for " + keeperDur(now.Sub(w.StepSince))
	}
	return line
}

// keeperWorkRows returns one row for each queued or running keeper work item on a task of goal.
func keeperWorkRows(snap snapshot, goal string, now time.Time) []string {
	if snap.KeeperWorkErr != nil {
		return []string{"✗ reading keeper work failed: " + snap.KeeperWorkErr.Error()}
	}
	in := map[string]bool{}
	for _, t := range snap.Tasks[goal] {
		in[t.ID] = true
	}
	var rows []string
	for _, w := range snap.KeeperWork {
		if !in[w.TaskID] {
			continue
		}
		row := fmt.Sprintf("keeper work: %s %s, %s", w.Kind, w.TaskID, w.State)
		switch {
		case w.State == store.KeeperWorkRunning && w.StartedAt.IsZero():
			// Claimed, not started: it waits, from its claim.
			note := "waiting"
			if w.Waiting != "" {
				note = w.Waiting
			}
			row = fmt.Sprintf("keeper work: %s %s, %s", w.Kind, w.TaskID, note)
			if !w.ClaimedAt.IsZero() {
				row += " for " + keeperDur(now.Sub(w.ClaimedAt))
			}
		case w.State == store.KeeperWorkRunning:
			row += " for " + keeperDur(now.Sub(w.StartedAt))
		case !w.QueuedAt.IsZero():
			row += " for " + keeperDur(now.Sub(w.QueuedAt))
		}
		if w.Reason != "" {
			row += ": " + strx.OneLine(w.Reason)
		}
		rows = append(rows, row)
	}
	return rows
}

// schedulerWatch returns the record of a live scheduler (`mill run`) of the repository
// at root: `mill run` records its watch from its start, and the record is live only while its
// process runs. Its merge tick keeps every goal of the repository, so the record counts for
// all of them, whatever goal the run was started with. Of several, the one that checked last is
// returned.
func schedulerWatch(ws []store.KeeperWatch, root string) (store.KeeperWatch, bool) {
	var best store.KeeperWatch
	found := false
	for _, w := range ws {
		if w.Command != "run" || !watching(w) || w.RepoRoot != root {
			continue
		}
		if !found || lastPass(w).After(lastPass(best)) {
			best, found = w, true
		}
	}
	return best, found
}

// watching reports whether w still watches: it is live, or it was stopped while its process
// still runs and passed after it was stopped.
func watching(w store.KeeperWatch) bool {
	if w.Live {
		return true
	}
	return w.OwnerLive && (w.PassStartedAt.After(w.StoppedAt) || w.PassEndedAt.After(w.StoppedAt))
}

// runKeeps returns the held run lock of the repository at root whose run keeps goal: it serves
// every goal or a set including goal, and is not marked stale.
func runKeeps(runs []runServes, root, goal string) (runServes, bool) {
	for _, r := range runs {
		if r.Repo != root || r.Stale != "" {
			continue
		}
		if r.Every || slices.Contains(r.Goals, goal) {
			return r, true
		}
	}
	return runServes{}, false
}

// lastPass returns when w's last pass ended, or started when it never ended; zero before any.
func lastPass(w store.KeeperWatch) time.Time {
	if w.PassEndedAt.IsZero() {
		return w.PassStartedAt
	}
	return w.PassEndedAt
}

// toggleGoalRun is k on goal g: it interrupts the goal's `mill run <goal>` when this dashboard
// started it, and otherwise starts it in the goal's repository. When a run that covers the goal
// holds the run lock it starts nothing and says which run covers the goal; when the holder runs
// something else it says what the holder runs. Nothing is started either when the holder cannot
// be read.
func (m *Model) toggleGoalRun(g store.Goal) tea.Cmd {
	args := []string{"run", g.ID}
	if e := m.cmds.latestRunning(isArgs(args...)); e != nil {
		m.cmds.interrupt(e, "run "+g.ID)
		return nil
	}
	dir, ok := m.goalDir("run", g)
	if !ok {
		return nil
	}
	lock, err := runLockScope(project.PathsAt(dir), g.ID)
	switch {
	case err != nil:
		m.refuse("k", g.ID, fmt.Sprintf("%v; nothing was started: press k to try again", err))
		return nil
	case lock.state == lockCovered:
		m.notice = fmt.Sprintf("%s (pid %d) already runs %s: no second run was started", lock.holderCmd(), lock.pid, g.ID)
		return nil
	case lock.state == lockOther:
		m.notice = lock.otherLine(g.ID)
		return nil
	}
	cmd, shown := m.cmds.startLogged(dir, g.ID+"-run.log", args...)
	if m.cmds.latestRunning(isArgs(args...)) != nil { // nil when it could not start
		m.notice = fmt.Sprintf("started mill run %s; press k again to interrupt it; log %s", g.ID, shown)
	}
	return cmd
}

// startLogged is start whose output also goes to <repo>/.mill/runs/<logName>, appended, where
// dir is the repository root. The command stays in the output panel
// and can be interrupted like any started command. It returns the wait command (nil when
// nothing started) and the log as the panel shows it. A log that cannot be opened starts
// nothing; a log that cannot be closed makes the wait report an error.
func (c *commands) startLogged(dir, logName string, args ...string) (tea.Cmd, string) {
	paths := project.PathsAt(dir)
	logPath := filepath.Join(paths.Runs, logName)
	shown := logPath
	if rel, err := filepath.Rel(dir, logPath); err == nil {
		shown = rel
	}
	name := "mill " + strings.Join(args, " ")
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		c.note("✗ %s: could not start: create the log directory: %v", name, err)
		return nil, shown
	}
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		c.note("✗ %s: could not start: open its log: %v", name, err)
		return nil, shown
	}
	out := &lockedBuffer{}
	p, err := c.runner.Start(dir, args, io.MultiWriter(out, log))
	if err != nil {
		c.note("✗ %s: could not start: %v", name, errors.Join(err, closeLog(log)))
		return nil, shown
	}
	c.nextID++
	e := &entry{id: c.nextID, args: args, proc: p, out: out}
	c.entries = append(c.entries, e)
	return func() tea.Msg {
		code, err := p.Wait()
		if cerr := closeLog(log); cerr != nil && err == nil {
			err = cerr
		}
		return procDoneMsg{id: e.id, code: code, err: err}
	}, shown
}

// closeLog closes the log f and says which log failed to close.
func closeLog(f *os.File) error {
	if err := f.Close(); err != nil {
		return fmt.Errorf("close log %s: %w", f.Name(), err)
	}
	return nil
}

// keeperDur is fmtElapsed without its zero parts: "40s", "4m", "4m05s", "2h", "1h05m".
func keeperDur(d time.Duration) string {
	s := fmtElapsed(d)
	if rest, ok := strings.CutPrefix(s, "0m"); ok {
		if rest = strings.TrimLeft(rest, "0"); rest == "s" {
			return "0s"
		}
		return rest
	}
	s = strings.TrimSuffix(s, "00s")
	if strings.HasSuffix(s, "h00m") {
		s = strings.TrimSuffix(s, "00m")
	}
	return s
}
