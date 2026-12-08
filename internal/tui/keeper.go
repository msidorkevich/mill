package tui

import (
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
