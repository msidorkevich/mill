package tui

import (
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/store"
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
		if t.Status == store.TaskPublished {
			published = true
		}
	}
	w, ok := store.WatchForGoal(snap.Keeper, root, goal)
	if r, held := schedulerWatch(snap.Keeper, root, goal); held {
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
	if !ok && !published {
		return "", false, false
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

// schedulerWatch returns the record of a live scheduler (`mill run`) covering goal of the
// repository at root: `mill run` records its watch from its start, for its goal or for every
// goal of the repository, and the record is live only while its process runs. A run scoped to
// another goal does not cover goal. Of several, the one that checked last is returned.
func schedulerWatch(ws []store.KeeperWatch, root, goal string) (store.KeeperWatch, bool) {
	var best store.KeeperWatch
	found := false
	for _, w := range ws {
		if w.Command != "run" || !w.Live || w.RepoRoot != root || (w.GoalID != "" && w.GoalID != goal) {
			continue
		}
		if !found || lastPass(w).After(lastPass(best)) {
			best, found = w, true
		}
	}
	return best, found
}

// lastPass returns when w's last pass ended, or started when it never ended; zero before any.
func lastPass(w store.KeeperWatch) time.Time {
	if w.PassEndedAt.IsZero() {
		return w.PassStartedAt
	}
	return w.PassEndedAt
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
