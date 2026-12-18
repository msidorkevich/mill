package keeper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// probeMergeBlockingGate is a gate command that writes its pid to a file and then blocks
// until it is killed: it reads a FIFO that nobody writes to, with shell builtins only, so it
// cannot end by itself however long the test takes. A gate that is gone was stopped.
func probeMergeBlockingGate(t *testing.T) (cmd, pidFile string) {
	t.Helper()
	dir := t.TempDir()
	pidFile = filepath.Join(dir, "gate.pid")
	fifo := filepath.Join(dir, "never")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifo, err)
	}
	return "echo $$ > " + testenv.Quote(pidFile+".tmp") + " && mv " + testenv.Quote(pidFile+".tmp") + " " + testenv.Quote(pidFile) +
		" && exec 9<> " + testenv.Quote(fifo) + " && read -r _ <&9", pidFile
}

// probeMergeWaitPID waits for the gate's pid file and returns the pid. It fails the test as
// soon as done is closed first.
func probeMergeWaitPID(t *testing.T, pidFile string, done <-chan struct{}) int {
	t.Helper()
	var raw []byte
	ended := false
	testenv.Eventually(t, "the start of the gate", func() bool {
		if b, err := os.ReadFile(pidFile); err == nil {
			raw = b
			return true
		}
		select {
		case <-done:
			ended = true
			return true
		default:
			return false
		}
	})
	if ended {
		t.Fatal("the check ended before its gate started")
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid file %s: %v", pidFile, err)
	}
	return pid
}

// probeMergeGone waits until process pid no longer exists. The gate cannot end by itself, so
// that proves it was stopped. One still running when the wait gives up is killed.
func probeMergeGone(t *testing.T, pid int) {
	t.Helper()
	gone := func() bool { return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) }
	defer func() {
		if !gone() {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Errorf("kill gate process %d: %v", pid, err)
			}
		}
	}()
	testenv.Eventually(t, fmt.Sprintf("the gate process %d to be stopped", pid), gone)
}

func TestCombinedCheckStopsWhenBranchMergesDuringSingleProbe(t *testing.T) {
	t.Parallel()
	gateCmd, pidFile := probeMergeBlockingGate(t)
	e := cmsSetup(t, gateCmd, nil)
	a := e.ids[0]
	head := cmsHead(t, e, a)
	git(t, e.root, "push", "-q", "origin", head+":refs/cms/a")

	type outcome struct {
		res CombinedResult
		err error
	}
	done := make(chan struct{})
	got := make(chan outcome, 1)
	go func() {
		defer close(done)
		res, err := Combined(context.Background(), e.o)
		got <- outcome{res, err}
	}()
	pid := probeMergeWaitPID(t, pidFile, done)
	// Someone merges a into the remote base while the only probe's gate runs.
	git(t, e.root, "--git-dir="+e.bare, "update-ref", "refs/heads/main", head)

	// The gate cannot end by itself: the check returns only once it stopped the gate.
	t.Cleanup(func() {
		if !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
				t.Errorf("kill gate process %d: %v", pid, err)
			}
		}
	})
	o := testenv.Receive(t, "the end of the check after the merge", got)
	probeMergeGone(t, pid)
	if o.err != nil {
		t.Fatalf("Combined: %v\n%s", o.err, e.out)
	}
	res := o.res
	if !res.Ran || res.Passed || res.Verdict != "" || strings.Join(res.Stopped, " ") != a {
		t.Fatalf("result = %+v, want a stopped check without verdict naming %s\n%s", res, a, e.out)
	}
	want := "combined check: stopped, " + a + " merged during the check; the next pass rechecks"
	if !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	if strings.Contains(e.out.String(), "interrupted") {
		t.Fatalf("output reports an interruption:\n%s", e.out)
	}
	ev, ok, err := e.o.Store.LatestEvent(context.Background(), "combined-stopped")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !strings.Contains(string(ev.Data), `"reason":"stopped: `+a+` merged during the check"`) {
		t.Fatalf("combined-stopped event = %s (found %v), want one with the stopped reason", ev.Data, ok)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none for a stopped check", n)
	}
	if claims := e.liveClaims(t); len(claims) != 0 {
		t.Fatalf("claims left after the stop: %+v", claims)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedCheckWithoutMergeDuringProbeGivesVerdict(t *testing.T) {
	t.Parallel()
	e := cmsSetup(t, "true", nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed || res.Verdict != "green" || len(res.Stopped) != 0 || len(res.Probes) != 1 {
		t.Fatalf("result = %+v, want green after one probe\n%s", res, e.out)
	}
	if strings.Contains(e.out.String(), "stopped") {
		t.Fatalf("output reports a stop:\n%s", e.out)
	}
	if _, ok, err := e.o.Store.LatestEvent(context.Background(), "combined-stopped"); err != nil || ok {
		t.Fatalf("combined-stopped event found = %v, %v; want none", ok, err)
	}
	if n := cmsCheckedEvents(t, e); n != 1 {
		t.Fatalf("combined-checked events = %d, want 1", n)
	}
}

func TestCombinedCheckFetchFailureDuringProbeIsAnError(t *testing.T) {
	t.Parallel()
	gateCmd, pidFile := probeMergeBlockingGate(t)
	e := cmsSetup(t, gateCmd, errors.New("remote unreachable"))
	done := make(chan struct{})
	var res CombinedResult
	var err error
	go func() {
		defer close(done)
		res, err = Combined(context.Background(), e.o)
	}()
	// The first check fails within a millisecond, maybe before the gate wrote its pid.
	testenv.Receive(t, "the end of the check after the failed fetch", done)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "remote unreachable") ||
		!strings.Contains(err.Error(), "next pass retries") {
		t.Fatalf("Combined = %+v, %v; want the failed fetch of origin with the retry wording\n%s", res, err, e.out)
	}
	if len(res.Stopped) != 0 || res.Verdict != "" {
		t.Fatalf("result = %+v, want neither stopped nor a verdict", res)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none", n)
	}
	if b, rerr := os.ReadFile(pidFile); rerr == nil {
		pid, aerr := strconv.Atoi(strings.TrimSpace(string(b)))
		if aerr != nil {
			t.Fatalf("pid file %s: %v", pidFile, aerr)
		}
		probeMergeGone(t, pid)
	}
}
