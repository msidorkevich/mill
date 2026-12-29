package tui

import (
	"fmt"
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

// startedKeep is the `mill keep <goal> --watch` k started for a goal.
type startedKeep struct {
	started time.Time // when k started it: its watch record is not older
	watch   int64     // the id of its watch record; 0 until the record is seen
	// reported is the end of the last pass reported in the output panel; zero before any.
	reported time.Time
}

// toggleKeepWatch is k on goal g: it interrupts the goal's `mill keep <goal> --watch` when this
// dashboard runs it, and otherwise starts it in the goal's repository. While a `mill run` that
// is not limited to one task holds the run lock it starts nothing and says that the run keeps
// the goal; nothing is started either when the holder cannot be read.
func (m *Model) toggleKeepWatch(g store.Goal) tea.Cmd {
	args := []string{"keep", g.ID, "--watch"}
	if e := m.cmds.latestRunning(isArgs(args...)); e != nil {
		m.cmds.interrupt(e, "keep "+g.ID)
		return nil
	}
	dir, ok := m.goalDir("keep", g)
	if !ok {
		return nil
	}
	lock, err := runLockScope(project.PathsAt(dir), g.ID)
	switch {
	case err != nil:
		m.refuse("k", g.ID, fmt.Sprintf("%v; nothing was started: press k to try again", err))
		return nil
	case lock.state != lockFree && lock.scope.Task == "":
		m.notice = fmt.Sprintf("%s (pid %d) already keeps %s: it watches every goal of the repository, so no second watch was started", lock.holderCmd(), lock.pid, g.ID)
		return nil
	}
	now := m.opts.Now()
	cmd := m.cmds.start(dir, args...)
	if m.cmds.latestRunning(isArgs(args...)) != nil { // nil when it could not start
		if m.keeps == nil {
			m.keeps = map[string]*startedKeep{}
		}
		m.keeps[g.ID] = &startedKeep{started: now}
		m.notice = fmt.Sprintf("started a keeper watch of %s; the output panel shows what each pass did", g.ID)
	}
	return cmd
}

// reportPasses adds one line to the output panel for each pass that ended since the last
// refresh in a watch k started.
func (m *Model) reportPasses() {
	for _, w := range m.snap.Keeper {
		k := m.keeps[w.GoalID]
		if k == nil || w.Command != "keep" || w.StartedAt.Before(k.started) {
			continue
		}
		if k.watch == 0 {
			k.watch = w.ID
		}
		if w.ID != k.watch || !w.PassEndedAt.After(k.reported) {
			continue
		}
		k.reported = w.PassEndedAt
		if w.PassError != "" {
			m.cmds.note("✗ keep %s: the pass failed: %s", w.GoalID, strx.OneLine(w.PassError))
			continue
		}
		m.cmds.note("keep %s: %s", w.GoalID, passDid(w.Actions))
	}
}

// passDid names what a keeper pass with the recorded actions changed, or "nothing to do" when
// it only checked.
func passDid(actions []string) string {
	var did []string
	for _, a := range actions {
		switch a {
		case "checked merges", "polled CI", "combined check passed":
		default:
			did = append(did, a)
		}
	}
	if len(did) == 0 {
		return "nothing to do"
	}
	return strings.Join(did, ", ")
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
