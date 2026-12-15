package keeper

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// probeMergeDeadline is how long a stopped check may take: far shorter than
// probeMergeGateSeconds, the runtime of the blocking gate.
const (
	probeMergeDeadline    = 20 * time.Second
	probeMergeGateSeconds = 600
)

// probeMergeBlockingGate is a gate command that writes its pid to a file and then blocks until
// it is killed.
func probeMergeBlockingGate(t *testing.T) (cmd, pidFile string) {
	t.Helper()
	pidFile = filepath.Join(t.TempDir(), "gate.pid")
	return "echo $$ > '" + pidFile + ".tmp' && mv '" + pidFile + ".tmp' '" + pidFile + "' && exec sleep " +
		strconv.Itoa(probeMergeGateSeconds), pidFile
}

// probeMergeWaitPID polls, with a deadline, for the gate's pid file and returns the pid.
func probeMergeWaitPID(t *testing.T, pidFile string, done <-chan struct{}) int {
	t.Helper()
	deadline := time.Now().Add(probeMergeDeadline)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatalf("pid file %s: %v", pidFile, err)
			}
			return pid
		}
		select {
		case <-done:
			t.Fatal("the check ended before its gate started")
		case <-time.After(5 * time.Millisecond):
		}
	}
	t.Fatal("the gate did not start within the deadline")
	return 0
}

// probeMergeGone polls, with a deadline, until process pid no longer exists.
func probeMergeGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(probeMergeDeadline)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("gate process %d still runs after the check stopped", pid)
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
	start := time.Now()
	go func() {
		defer close(done)
		res, err := Combined(context.Background(), e.o)
		got <- outcome{res, err}
	}()
	pid := probeMergeWaitPID(t, pidFile, done)
	// Someone merges a into the remote base while the only probe's gate runs.
	git(t, e.root, "--git-dir="+e.bare, "update-ref", "refs/heads/main", head)

	var o outcome
	select {
	case o = <-got:
	case <-time.After(probeMergeDeadline):
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the check did not stop within %s of the merge\n%s", probeMergeDeadline, e.out)
	}
	if took := time.Since(start); took >= probeMergeGateSeconds*time.Second {
		t.Fatalf("the check took %s, as long as the gate", took)
	}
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
	probeMergeGone(t, pid)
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
	select {
	case <-done:
	case <-time.After(probeMergeDeadline):
		t.Fatalf("the check did not fail within %s of the failed fetch\n%s", probeMergeDeadline, e.out)
	}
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
