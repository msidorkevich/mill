package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// maxActionWidth truncates the latest action, like `mill watch`.
const maxActionWidth = 80

// activity is what a running or claimed task is doing, as the old Agents view and `mill watch` read it:
// the step (the running attempt's role, or the stage mill runs itself), when the step
// started, the attempt number and the latest action. For a claimed task the step is what the
// claiming command says it is doing.
type activity struct {
	N      int
	Step   string
	Since  time.Time
	Detail string
}

// activities maps each running or claimed task to its activity: running attempts first, then
// the stages mill runs itself (gate, prepare, ...), then the claims on the other tasks.
// reason (if not nil) is a task's reason: a gate waiting for the load shows the load it waits
// on, "waiting for load (<L> > gate_max_load <M>)".
func activities(paths project.Paths, running []store.Attempt, stages []store.RunningStage, claims map[string]store.TaskClaim, reason func(id string) string) map[string]activity {
	out := map[string]activity{}
	for _, a := range running {
		out[a.TaskID] = activity{N: a.N, Step: a.Role, Since: a.StartedAt, Detail: latestAction(paths, a)}
	}
	for _, r := range stages {
		if _, ok := out[r.TaskID]; ok {
			continue
		}
		step := r.Phase
		if step == "" {
			step = "running"
		}
		if r.Phase == store.PhaseLoadWait && reason != nil {
			if why := reason(r.TaskID); strings.HasPrefix(why, store.PhaseLoadWait+" (") {
				step = why
			}
		}
		out[r.TaskID] = activity{N: r.N, Step: step, Since: r.Since, Detail: stageDetail(paths, r)}
	}
	for id, c := range claims {
		if _, ok := out[id]; ok {
			continue
		}
		step := c.Activity
		if step == "" {
			step = c.Command
		}
		since := c.ActivitySince
		if since.IsZero() {
			since = c.ClaimedAt
		}
		out[id] = activity{Step: step, Since: since}
	}
	return out
}

// stageDetail describes a stage mill runs itself. For a gate it is the newest gate log's last non-empty line and its path.
func stageDetail(paths project.Paths, r store.RunningStage) string {
	if r.Phase != store.PhaseGate {
		return "-"
	}
	dir := filepath.Join(paths.Runs, r.TaskID, fmt.Sprintf("a%d", r.N))
	logs, _ := filepath.Glob(filepath.Join(dir, "gate-*.log"))
	if len(logs) == 0 {
		return "(no gate log yet)"
	}
	sort.Strings(logs)
	newest, newestMod := "", time.Time{}
	for _, l := range logs {
		if st, err := os.Stat(l); err == nil && !st.ModTime().Before(newestMod) {
			newest, newestMod = l, st.ModTime()
		}
	}
	if newest == "" {
		return "(gate log unreadable: " + logs[0] + ")"
	}
	data, err := os.ReadFile(newest)
	if err != nil {
		return "(gate log unreadable: " + err.Error() + ")"
	}
	last := ""
	for _, line := range strings.Split(string(data), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			last = l
		}
	}
	if r := []rune(last); len(r) > maxActionWidth {
		last = string(r[:maxActionWidth-1]) + "…"
	}
	if last == "" {
		return newest
	}
	return last + " (" + newest + ")"
}

// latestAction is the latest action in the attempt's agent log; a log path recorded relative
// to the repository is read from the repository of paths.
func latestAction(paths project.Paths, a store.Attempt) string {
	if a.LogPath == "" {
		return "-"
	}
	act, err := runner.LastAction(inRepo(paths, a.LogPath))
	switch {
	case err != nil:
		return "(stream unreadable: " + err.Error() + ")"
	case act == "":
		return "-"
	}
	if r := []rune(act); len(r) > maxActionWidth {
		act = string(r[:maxActionWidth-1]) + "…"
	}
	return act
}

func fmtElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if h := int(d.Hours()); h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}
