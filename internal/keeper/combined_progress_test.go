package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
)

// cpeStart is the injected clock's time: every read returns it.
var cpeStart = time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

// cpeEvents returns every event, in order.
func cpeEvents(t *testing.T, s *store.Store) []store.Event {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func cpeKinds(evs []store.Event, kind string) []store.Event {
	var out []store.Event
	for _, ev := range evs {
		if ev.Kind == kind {
			out = append(out, ev)
		}
	}
	return out
}

func cpeDecode(t *testing.T, ev store.Event, v any) {
	t.Helper()
	if err := json.Unmarshal(ev.Data, v); err != nil {
		t.Fatalf("%s event: %v", ev.Kind, err)
	}
}

func TestCombinedRecordsStartedAndProbeEventsBeforeChecked(t *testing.T) {
	t.Parallel()
	// Each branch alone is green; a and c together are red.
	e := combinedSetup(t, "! { test -f a.txt && test -f c.txt; }", []string{"a", "b", "c"}, nil)
	e.o.Now = func() time.Time { return cpeStart }
	ctx := context.Background()
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if res.Culprit != e.ids[2] || res.Partner != e.ids[0] {
		t.Fatalf("result = %+v", res)
	}

	runs := filepath.Join(e.o.Paths.Runs, "combined")
	entries, err := os.ReadDir(runs)
	if err != nil {
		t.Fatal(err)
	}
	logDir := ""
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), ".") {
			t.Fatalf("log directory %s starts with a dot", en.Name())
		}
		if strings.HasPrefix(en.Name(), "combined-") {
			logDir = filepath.Join(runs, en.Name())
		}
	}
	if logDir == "" {
		t.Fatalf("no combined-* directory in %s: %v", runs, entries)
	}

	all := cpeEvents(t, e.o.Store)
	started, probes, checked := cpeKinds(all, "combined-started"), cpeKinds(all, "combined-probe"), cpeKinds(all, "combined-checked")
	if len(started) != 1 || len(checked) != 1 || len(probes) != len(res.Probes) {
		t.Fatalf("started %d, probes %d (result has %d), checked %d", len(started), len(probes), len(res.Probes), len(checked))
	}
	if started[0].Seq > probes[0].Seq || probes[len(probes)-1].Seq > checked[0].Seq {
		t.Fatalf("events out of order: started %d, probes %d..%d, checked %d",
			started[0].Seq, probes[0].Seq, probes[len(probes)-1].Seq, checked[0].Seq)
	}

	var s struct {
		Tasks       []string  `json:"tasks"`
		Goals       []string  `json:"goals"`
		BranchCount int       `json:"branch_count"`
		Base        string    `json:"base"`
		LogDir      string    `json:"log_dir"`
		StartedAt   time.Time `json:"started_at"`
	}
	cpeDecode(t, started[0], &s)
	if strings.Join(s.Tasks, " ") != strings.Join(e.ids, " ") || strings.Join(s.Goals, " ") != e.goal ||
		s.BranchCount != 3 || s.Base == "" || s.LogDir != logDir || !s.StartedAt.Equal(cpeStart) ||
		started[0].GoalID != "" || started[0].TaskID != "" {
		t.Fatalf("combined-started = %+v (goal %q task %q), want log dir %s", s, started[0].GoalID, started[0].TaskID, logDir)
	}

	for i, ev := range probes {
		var p struct {
			Probe       int       `json:"probe"`
			BranchCount int       `json:"branch_count"`
			StartedAt   time.Time `json:"started_at"`
			LogDir      string    `json:"log_dir"`
		}
		cpeDecode(t, ev, &p)
		if p.Probe != i+1 || p.BranchCount != len(res.Probes[i].Branches) || !p.StartedAt.Equal(cpeStart) ||
			p.LogDir != logDir || ev.GoalID != "" || ev.TaskID != "" {
			t.Fatalf("combined-probe %d = %+v, want branch count %d and log dir %s", i+1, p, len(res.Probes[i].Branches), logDir)
		}
	}

	var c struct {
		Culprit   string    `json:"culprit"`
		Partner   string    `json:"partner"`
		LogDir    string    `json:"log_dir"`
		StartedAt time.Time `json:"started_at"`
	}
	cpeDecode(t, checked[0], &c)
	if c.Culprit != res.Culprit || c.Partner != res.Partner || c.LogDir != logDir || !c.StartedAt.Equal(cpeStart) {
		t.Fatalf("combined-checked = %+v, want culprit %s partner %s log dir %s", c, res.Culprit, res.Partner, logDir)
	}
	if n := len(cpeKinds(all, "combined-stopped")); n != 0 {
		t.Fatalf("combined-stopped events = %d, want none for a finished check", n)
	}
	e.assertNoThrowaway(t)
}

// cpeStopped returns the single combined-stopped event's data.
func cpeStopped(t *testing.T, s *store.Store) (logDir, reason string) {
	t.Helper()
	evs := cpeKinds(cpeEvents(t, s), "combined-stopped")
	if len(evs) != 1 {
		t.Fatalf("combined-stopped events = %d, want 1", len(evs))
	}
	var d struct {
		LogDir string `json:"log_dir"`
		Reason string `json:"reason"`
	}
	cpeDecode(t, evs[0], &d)
	return d.LogDir, d.Reason
}

func TestCombinedRecordsStoppedWhenBranchMergesDuringCheck(t *testing.T) {
	t.Parallel()
	e := cmsSetup(t, cmsRedGate, nil)
	e.o.Cfg.CheckCmd = cmsMergingGate(t, e, cmsRedGate)
	res, err := Combined(context.Background(), e.o)
	if err != nil || len(res.Stopped) == 0 {
		t.Fatalf("result = %+v, err = %v; want a stopped check\n%s", res, err, e.out)
	}
	logDir, reason := cpeStopped(t, e.o.Store)
	if !strings.HasPrefix(filepath.Base(logDir), "combined-") || !strings.Contains(reason, e.ids[0]) {
		t.Fatalf("combined-stopped log_dir = %q reason = %q", logDir, reason)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none", n)
	}
}

func TestCombinedRecordsStoppedWhenCheckFails(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.Host = failingHost{name: "exec"}
	_, err := Combined(context.Background(), e.o)
	if err == nil {
		t.Fatal("Combined succeeded; want an error")
	}
	logDir, reason := cpeStopped(t, e.o.Store)
	if !strings.HasPrefix(filepath.Base(logDir), "combined-") || !strings.Contains(reason, "could not run") {
		t.Fatalf("combined-stopped log_dir = %q reason = %q", logDir, reason)
	}
	e.assertNoThrowaway(t)
}

// cpeClosingHost closes the store and then cannot start any process, so the check fails and
// cannot record anything afterwards.
type cpeClosingHost struct{ s *store.Store }

func (h cpeClosingHost) Name() string { return "exec" }
func (h cpeClosingHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	h.s.Close()
	return nil, errors.New("no such host")
}

func TestCombinedReturnsFailureToRecordStop(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.Host = cpeClosingHost{s: e.o.Store}
	_, err := Combined(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "record the combined check's stop") {
		t.Fatalf("err = %v; want it to name the failure to record the stop", err)
	}
	if !strings.Contains(err.Error(), "could not run") {
		t.Fatalf("err = %v; want the check's own failure too", err)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedRecordsStoppedWhenWorktreeRemovalFails(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root removes read-only directories")
	}
	// The gate passes but leaves a read-only directory with a file in the worktree, so
	// removing the worktree fails after the verdict.
	e := combinedSetup(t, "mkdir ro && touch ro/f && chmod 555 ro", []string{"a", "b"}, nil)
	wtRoot := e.o.Cfg.Worktrees(e.root, "")
	t.Cleanup(func() {
		filepath.WalkDir(wtRoot, func(p string, d os.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	_, err := Combined(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "removing the throwaway worktree") {
		t.Fatalf("err = %v; want the failure to remove the worktree\n%s", err, e.out)
	}
	logDir, reason := cpeStopped(t, e.o.Store)
	if !strings.HasPrefix(filepath.Base(logDir), "combined-") || !strings.Contains(reason, "removing the throwaway worktree") {
		t.Fatalf("combined-stopped log_dir = %q reason = %q", logDir, reason)
	}
	if n := len(cpeKinds(cpeEvents(t, e.o.Store), "combined-checked")); n != 0 {
		t.Fatalf("combined-checked events = %d, want none", n)
	}
}
