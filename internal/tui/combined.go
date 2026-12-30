package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// combinedActivity ends the claim activity of a process running the combined check.
const combinedActivity = "combined check"

// combinedCheck is the latest combined check, read from its combined-* events.
type combinedCheck struct {
	Goals    []string // the goals whose ready branches it merges
	Branches int
	LogDir   string // its gate logs are below it
	Running  bool
	// Probe is the number of the running probe (0 before the first), ProbeAt its start.
	Probe   int
	ProbeAt time.Time
	Started time.Time
	// Result is "green", "red" or "stopped" once finished, "" while running or when there is none.
	Result  string
	Verdict string
	Culprit string
	Partner string
}

// shownFor reports whether the Tasks pane of goal shows the check's row.
func (c combinedCheck) shownFor(goal string) bool {
	return goal != "" && (c.Running || c.Result != "") && slices.Contains(c.Goals, goal)
}

// row renders the check's line of the Tasks pane at now.
func (c combinedCheck) row(now time.Time) string {
	line := fmt.Sprintf("combined check  %d branches  ", c.Branches)
	switch {
	case c.Running && c.Probe > 0:
		return line + fmt.Sprintf("probe %d %s", c.Probe, fmtElapsed(now.Sub(c.ProbeAt)))
	case c.Running:
		return line + "starting " + fmtElapsed(now.Sub(c.Started))
	case c.Result == "red":
		line += "red: " + c.Culprit
		switch {
		case c.Partner != "":
			line += " (with " + c.Partner + ")"
		case c.Verdict == "several":
			line += " (with several)"
		}
		return line
	}
	return line + c.Result
}

// combinedEvent is the data of the combined-* events the row reads.
type combinedEvent struct {
	Goals       []string  `json:"goals"`
	Tasks       []string  `json:"tasks"`
	Branches    []string  `json:"branches"`
	BranchCount int       `json:"branch_count"`
	LogDir      string    `json:"log_dir"`
	StartedAt   time.Time `json:"started_at"`
	Probe       int       `json:"probe"`
	Result      string    `json:"result"`
	Verdict     string    `json:"verdict"`
	Culprit     string    `json:"culprit"`
	Partner     string    `json:"partner"`
	// Owner, PID, Command and Executable name the process running a started check.
	Owner      string `json:"owner"`
	PID        int    `json:"pid"`
	Command    string `json:"command"`
	Executable string `json:"executable"`
}

// claimerAliveStore judges whether the process of a claimer still runs (*store.Store does).
type claimerAliveStore interface {
	ClaimerAlive(ctx context.Context, c store.Claimer) (bool, error)
}

// latestCombined reads the newest event of kind; ok is false when there is none.
func latestCombined(ctx context.Context, s Store, kind string) (store.Event, combinedEvent, bool, error) {
	ev, ok, err := s.LatestEvent(ctx, kind)
	if err != nil || !ok {
		return ev, combinedEvent{}, false, err
	}
	var d combinedEvent
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return ev, d, false, fmt.Errorf("%s event %d is unreadable: %w; check the mill database", kind, ev.Seq, err)
	}
	if d.StartedAt.IsZero() {
		d.StartedAt = ev.At
	}
	return ev, d, true, nil
}

// readCombined describes the latest combined check. It runs while its combined-started event
// is newer than every combined-checked and combined-stopped event and either a live claim's
// activity ends in "combined check" or the process that recorded combined-started still runs
// (the check holds no claim while it waits for a gate slot or runs the base); otherwise the
// newer of those two is its result.
func readCombined(ctx context.Context, s Store, claims map[string]store.TaskClaim) (combinedCheck, error) {
	var evs [4]store.Event
	var data [4]combinedEvent
	var ok [4]bool
	for i, kind := range []string{"combined-started", "combined-probe", "combined-checked", "combined-stopped"} {
		var err error
		if evs[i], data[i], ok[i], err = latestCombined(ctx, s, kind); err != nil {
			return combinedCheck{}, err
		}
	}
	const started, probe, checked, stopped = 0, 1, 2, 3
	var c combinedCheck
	live := false
	for _, cl := range claims {
		if strings.HasSuffix(cl.Activity, combinedActivity) {
			live = true
		}
	}
	newer := func(a, b int) bool { return ok[a] && (!ok[b] || evs[a].Seq > evs[b].Seq) }
	if ok[started] {
		c.Goals, c.Branches, c.LogDir, c.Started = data[started].Goals, data[started].BranchCount, data[started].LogDir, data[started].StartedAt
	}
	if !live && ok[started] && newer(started, checked) && newer(started, stopped) {
		if a, can := s.(claimerAliveStore); can && data[started].PID > 0 {
			d := data[started]
			var err error
			live, err = a.ClaimerAlive(ctx, store.Claimer{Owner: d.Owner, PID: d.PID, Command: d.Command, Executable: d.Executable})
			if err != nil {
				return combinedCheck{}, fmt.Errorf("tell whether the combined check started at %s still runs: %w", d.StartedAt.Format(time.RFC3339), err)
			}
		}
	}
	if newer(started, checked) && newer(started, stopped) && live {
		c.Running = true
		if ok[probe] && evs[probe].Seq > evs[started].Seq {
			c.Probe, c.ProbeAt = data[probe].Probe, data[probe].StartedAt
		}
		return c, nil
	}
	last := checked
	if newer(stopped, checked) {
		last = stopped
	}
	if !ok[last] {
		return combinedCheck{}, nil
	}
	d := data[last]
	if !ok[started] || d.LogDir != data[started].LogDir {
		// The start of this result was followed by another start: what it covered is in the
		// result itself (a stopped check records only its log directory).
		c = combinedCheck{LogDir: d.LogDir, Branches: len(d.Branches)}
		for _, id := range d.Branches {
			if g, _ := store.SplitTaskID(id); g != "" && !slices.Contains(c.Goals, g) {
				c.Goals = append(c.Goals, g)
			}
		}
	}
	c.Result, c.Verdict, c.Culprit, c.Partner = d.Result, d.Verdict, d.Culprit, d.Partner
	if last == stopped {
		c.Result = "stopped"
	}
	return c, nil
}

// newestGateLog returns the newest gate-*.log below dir.
func newestGateLog(dir string) (string, error) {
	if dir == "" {
		return "", fmt.Errorf("the combined check recorded no log directory")
	}
	newest, at := "", time.Time{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasPrefix(d.Name(), "gate-") || !strings.HasSuffix(d.Name(), ".log") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if newest == "" || info.ModTime().After(at) {
			newest, at = path, info.ModTime()
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("read the gate logs in %s: %w", dir, err)
	}
	if newest == "" {
		return "", fmt.Errorf("no gate log in %s yet; wait for the first probe to run its gate", dir)
	}
	return newest, nil
}

// gateLogView is the overlay that shows the combined check's newest gate log.
type gateLogView struct {
	dir  string
	path string
	text string
	err  string
}

// read reads the newest gate log of the check again.
func (v *gateLogView) read() {
	v.text, v.err = "", ""
	path, err := newestGateLog(v.dir)
	if err != nil {
		v.err = err.Error()
		return
	}
	v.path = path
	b, err := os.ReadFile(path)
	if err != nil {
		v.err = fmt.Sprintf("read the gate log: %v", err)
		return
	}
	v.text = string(b)
}

// View shows the log's path and as many of its last lines as fit.
func (v *gateLogView) View(width, height int) string {
	if v.err != "" {
		return clip("✗ "+v.err, width, height)
	}
	lines := strings.Split(strings.TrimRight(v.text, "\n"), "\n")
	if n := max(1, height-1); len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return clip(v.path+"\n"+strings.Join(lines, "\n"), width, height)
}

// openGateLog opens the gate log overlay on the combined check's newest gate log, or refuses
// on the status line when there is none.
func (m *Model) openGateLog() {
	v := &gateLogView{dir: m.snap.Combined.LogDir}
	v.read()
	if v.err != "" {
		m.refuse("g", "", v.err)
		return
	}
	m.gateLog = v
	m.overlay = overlayGateLog
}
