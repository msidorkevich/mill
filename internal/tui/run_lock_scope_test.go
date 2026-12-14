//go:build unix

package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runlock"
)

// scopeSetup opens the dashboard over actStore, polling every millisecond, with goal g1
// selected in the Goals pane.
func scopeSetup(t *testing.T) *actRig {
	t.Helper()
	r := actModel(t, actStore(t))
	r.m.opts.PollInterval = time.Millisecond
	actSelectGoal(t, r, "g1")
	return r
}

// scopeHold takes the run lock of the dashboard's repository for sc, as a running
// `mill run` would, until the test ends.
func scopeHold(t *testing.T, r *actRig, sc runlock.Scope) {
	t.Helper()
	path := r.m.opts.Paths.RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireScoped(path, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
}

// scopeStatusLine returns the dashboard's status line (above the key help).
func scopeStatusLine(m *Model) string {
	lines := dashLines(m)
	if len(lines) < 2 {
		return ""
	}
	return lines[len(lines)-2]
}

// scopeWantLine fails unless the status line is want.
func scopeWantLine(t *testing.T, m *Model, want string) {
	t.Helper()
	if s := scopeStatusLine(m); s != want {
		t.Errorf("status line = %q, want %q\n%s", s, want, screen(m))
	}
}

// scopeNoDetached fails when a detached run was started.
func scopeNoDetached(t *testing.T, f *FakeRunner) {
	t.Helper()
	if got := detachedStarts(f); len(got) != 0 {
		t.Errorf("detached starts = %+v, want none", got)
	}
}

// scopeOneDetached fails unless exactly one detached run with args, logging to log under the
// dashboard's repository, was started.
func scopeOneDetached(t *testing.T, r *actRig, log string, args ...string) {
	t.Helper()
	root := r.m.opts.Paths.Root
	want := filepath.Join(root, ".mill", "runs", log)
	got := detachedStarts(r.f)
	if len(got) != 1 || !slices.Equal(got[0].Args, args) || got[0].LogPath != want || got[0].Dir != root {
		t.Errorf("detached starts = %+v, want one of %q in %s logging to %s", got, args, root, want)
	}
}

// scopeRetry selects the blocked task g1/b in the Tasks pane and retries it.
func scopeRetry(t *testing.T, r *actRig) {
	t.Helper()
	actSelectTask(t, r, "g1/b")
	drain(r.m, press(r.m, "r"))
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], []string{"task", "retry", "g1/b"}) {
		t.Errorf("starts = %q, want one task retry g1/b", got)
	}
}

func TestRunLockScopeRRequestsGoalFromAnotherGoalRun(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	scopeHold(t, r, runlock.Scope{Goal: "g99"})
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	scopeWantLine(t, r.m, fmt.Sprintf("goal g1 requested: the running mill run g99 (pid %d) takes it up and runs it with its own goals; follow it with mill watch", os.Getpid()))
}

func TestRunLockScopeRNamesTaskHolder(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	scopeHold(t, r, runlock.Scope{Task: "g99/a"})
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	scopeWantLine(t, r.m, fmt.Sprintf("mill task run g99/a (pid %d) holds the run lock and runs only g99/a: g1 starts when it ends, or stop it and press S to run every goal", os.Getpid()))
}

func TestRunLockScopeRStartsNothingWhileItsGoalRuns(t *testing.T) {
	t.Parallel()
	for name, sc := range map[string]runlock.Scope{"same goal": {Goal: "g1"}, "joined goal": {Goal: "g99", Joined: []string{"g1"}}, "every goal": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := scopeSetup(t)
			scopeHold(t, r, sc)
			drain(r.m, press(r.m, "R"))
			scopeNoDetached(t, r.f)
			scopeWantLine(t, r.m, fmt.Sprintf("mill run (pid %d) already runs g1", os.Getpid()))
		})
	}
}

func TestRunLockScopeRStartsRunWhenLockIsFree(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	drain(r.m, press(r.m, "R"))
	scopeOneDetached(t, r, "g1-run.log", "run", "g1")
}

func TestRunLockScopeRShowsUnreadableLock(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root reads a file without permissions")
	}
	r := scopeSetup(t)
	path := r.m.opts.Paths.RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	drain(r.m, press(r.m, "R"))
	scopeNoDetached(t, r.f)
	if s := actStatus(r.m); !strings.HasPrefix(s, "✗ run g1: read the run lock ") {
		t.Errorf("status line = %q, want the lock error\n%s", s, screen(r.m))
	}
}

func TestRunLockScopeRetryStartsNothingWhileAnotherGoalRuns(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	scopeHold(t, r, runlock.Scope{Goal: "g99"})
	scopeRetry(t, r)
	scopeNoDetached(t, r.f)
	scopeWantLine(t, r.m, fmt.Sprintf("retried g1/b; mill run g99 (pid %d) holds the run lock and runs only g99: g1 starts when it ends, or stop it and press S to run every goal", os.Getpid()))
}

func TestRunLockScopeRetryLeavesTaskToCoveringRun(t *testing.T) {
	t.Parallel()
	for name, sc := range map[string]runlock.Scope{"same goal": {Goal: "g1"}, "joined goal": {Goal: "g99", Joined: []string{"g1"}}, "every goal": {}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := scopeSetup(t)
			scopeHold(t, r, sc)
			scopeRetry(t, r)
			scopeNoDetached(t, r.f)
			scopeWantLine(t, r.m, "retried g1/b; the running mill run picks it up")
		})
	}
}

func TestRunLockScopeRetryStartsRunWhenLockIsFree(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	scopeRetry(t, r)
	scopeOneDetached(t, r, "g1-run.log", "run", "g1")
	scopeWantLine(t, r.m, "retried g1/b; started mill run g1 in the background; log .mill/runs/g1-run.log")
}

func TestRunLockScopeSStartsRunOfEveryGoalInEachPane(t *testing.T) {
	t.Parallel()
	for name, keys := range map[string][]string{"goals": nil, "tasks": {"tab"}, "needs": {"tab", "tab"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := scopeSetup(t)
			press(r.m, keys...)
			drain(r.m, press(r.m, "S"))
			scopeOneDetached(t, r, "run.log", "run")
			scopeWantLine(t, r.m, "started mill run in the background; log .mill/runs/run.log")
		})
	}
}

func TestRunLockScopeSStartsNothingWhileLockIsHeld(t *testing.T) {
	t.Parallel()
	pid := os.Getpid()
	for name, tc := range map[string]struct {
		sc   runlock.Scope
		want string
	}{
		"one goal":   {runlock.Scope{Goal: "g99"}, fmt.Sprintf("mill run g99 (pid %d) holds the run lock: stop it, or wait for it to end, then press S to run every goal", pid)},
		"joined":     {runlock.Scope{Goal: "g99", Joined: []string{"g1"}}, fmt.Sprintf("mill run g99 + g1 (pid %d) holds the run lock: stop it, or wait for it to end, then press S to run every goal", pid)},
		"one task":   {runlock.Scope{Task: "g99/a"}, fmt.Sprintf("mill task run g99/a (pid %d) holds the run lock: stop it, or wait for it to end, then press S to run every goal", pid)},
		"every goal": {runlock.Scope{}, fmt.Sprintf("mill run (pid %d) already runs every goal", pid)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := scopeSetup(t)
			scopeHold(t, r, tc.sc)
			drain(r.m, press(r.m, "S"))
			scopeNoDetached(t, r.f)
			scopeWantLine(t, r.m, tc.want)
		})
	}
}

func TestRunLockScopeSIsInHelp(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	press(r.m, "?")
	if v := screen(r.m); !strings.Contains(v, "S                run every goal (mill run)") {
		t.Errorf("the help lacks S:\n%s", v)
	}
	if actionVerbs["S"] == "" {
		t.Error("actionVerbs lacks S")
	}
}
