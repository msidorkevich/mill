//go:build unix

package tui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// detachedStarts returns every StartDetached call, in order.
func detachedStarts(f *FakeRunner) []FakeCall {
	var out []FakeCall
	for _, c := range f.Calls() {
		if c.Method == "StartDetached" {
			out = append(out, c)
		}
	}
	return out
}

// wantOneDetachedRun fails unless f recorded exactly one detached `run goal` logging to
// <root>/.mill/runs/<goal>-run.log, and nothing else was started.
func wantOneDetachedRun(t *testing.T, f *FakeRunner, root, goal string) {
	t.Helper()
	got := detachedStarts(f)
	want := filepath.Join(root, ".mill", "runs", goal+"-run.log")
	if len(got) != 1 || !slices.Equal(got[0].Args, []string{"run", goal}) || got[0].LogPath != want {
		t.Errorf("detached starts = %+v, want one of run %s logging to %s", got, goal, want)
	}
	if s := starts(f); len(s) != 0 {
		t.Errorf("starts = %q, want none", s)
	}
}

func TestDetachedRunFromGoalsPaneReportsLog(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seed(t))
	if cmd := press(m, "R"); cmd != nil {
		t.Error("R returned a command that waits for the run")
	}
	wantOneDetachedRun(t, f, m.opts.Paths.Root, "g1")
	if v := screen(m); !strings.Contains(v, "started mill run g1 in the background; log .mill/runs/g1-run.log") {
		t.Errorf("output panel does not report the background run:\n%s", v)
	}
}

func TestStuckItemRunKeyStartsDetachedRun(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	items := append(actItems(), needs.Item{Kind: needs.KindStuck, GoalID: "g1", TaskID: "g1/run", Title: "RUN",
		What: "no live run works on it; run the goal", Command: "mill run g1", Key: "R"})
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == needs.KindStuck {
			break
		}
		press(r.m, "down")
	}
	if _, it := r.m.needs.selected(); it.Kind != needs.KindStuck {
		t.Fatal("no stuck item in the Needs you pane")
	}
	drain(r.m, press(r.m, "R"))
	wantOneDetachedRun(t, r.f, r.m.opts.Paths.Root, "g1")
	if s := actStatus(r.m); s != "" {
		t.Errorf("status line = %q, want none", s)
	}
}

func TestDetachedRunRefusedOnApprovePlanItem(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	press(r.m, "tab", "tab") // the approve-the-plan item sorts first
	if _, it := r.m.needs.selected(); it.Kind != needs.KindApprovePlan {
		t.Fatalf("selected item is %q, want %q", it.Kind, needs.KindApprovePlan)
	}
	drain(r.m, press(r.m, "R"))
	if c := r.f.Calls(); len(detachedStarts(r.f)) != 0 || len(starts(r.f)) != 0 {
		t.Errorf("R on an approve-the-plan item ran %+v, want nothing", c)
	}
	if got := actStatus(r.m); !strings.HasPrefix(got, "✗ run g2: ") {
		t.Errorf("status line = %q, want a refusal starting \"✗ run g2: \"", got)
	}
}

func TestDetachedRunSurvivesQuitAndPause(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seed(t))
	press(m, "R")
	press(m, "p")
	if v := screen(m); !strings.Contains(v, "nothing to pause") {
		t.Errorf("pause acted on the background run:\n%s", v)
	}
	press(m, "q")
	if !m.quitting {
		t.Fatal("q did not quit")
	}
	if p := f.Procs(); len(p) != 0 {
		t.Errorf("the dashboard holds processes it could interrupt: %v", p)
	}
	if c := f.Calls(); len(c) != 1 || c[0].Method != "StartDetached" {
		t.Errorf("calls = %+v, want only the detached start", c)
	}
}

func TestDetachedRunThatCannotStartIsReported(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seed(t))
	f.Script(FakeResult{StartErr: errors.New("no such file")}, "run", "g1")
	press(m, "R")
	v := screen(m)
	if !strings.Contains(v, "✗ mill run g1: could not start in the background: no such file") {
		t.Errorf("output panel lacks the start failure:\n%s", v)
	}
	if strings.Contains(v, "started mill run g1") {
		t.Errorf("a failed start is reported as started:\n%s", v)
	}
}

func TestDetachedExecRunnerStartsNewSessionAndAppendsToLog(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	exe := filepath.Join(dir, "fake-mill")
	script := "#!/bin/sh\n" +
		"read -r line || echo \"stdin is empty\"\n" +
		"echo \"pgid $(ps -o pgid= -p $$ | tr -d ' ')\"\n" +
		"echo \"args $*\" >&2\n" +
		"echo \"cwd $(pwd -P)\"\n"
	testenv.WriteExecutable(t, exe, []byte(script))
	work := t.TempDir()
	logPath := filepath.Join(work, ".mill", "runs", "g1-run.log") // the parent does not exist yet
	r := &ExecRunner{Exe: exe, Dir: t.TempDir()}
	pid, err := r.StartDetached(work, []string{"run", "g1"}, logPath, store.OpOriginDashboard)
	if err != nil {
		t.Fatal(err)
	}
	if pid <= 0 {
		t.Errorf("pid = %d, want the started process's id", pid)
	}

	// The dashboard does not wait for the command, so poll its log until the deadline.
	var log string
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("StartDetached returned without creating the log: %v", err)
		}
		if log = string(b); strings.Contains(log, "cwd ") {
			break
		}
		select {
		case <-deadline.C:
			t.Fatalf("the log never got the script's output; it has:\n%s", log)
		case <-tick.C:
		}
	}

	for _, want := range []string{"stdin is empty", "args run g1"} {
		if !strings.Contains(log, want) {
			t.Errorf("log lacks %q:\n%s", want, log)
		}
	}
	realWork, err := filepath.EvalSymlinks(work)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log, "cwd "+realWork) {
		t.Errorf("the command did not run in %s:\n%s", realWork, log)
	}
	var pgid int
	for _, l := range strings.Split(log, "\n") {
		if v, ok := strings.CutPrefix(l, "pgid "); ok {
			if pgid, err = strconv.Atoi(v); err != nil {
				t.Fatalf("bad pgid line %q: %v", l, err)
			}
		}
	}
	if pgid == 0 {
		t.Fatalf("the log has no pgid line:\n%s", log)
	}
	if own := syscall.Getpgrp(); pgid == own {
		t.Errorf("the detached command runs in the test's process group %d", own)
	}
	if pgid != pid {
		t.Errorf("process group = %d, want the detached command's own (pid %d): Setsid makes it a group leader", pgid, pid)
	}
}
