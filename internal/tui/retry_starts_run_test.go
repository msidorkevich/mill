//go:build unix

package tui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runlock"
)

// retryRunSetup opens the dashboard over actStore, polling every millisecond, with the blocked
// goal task g1/b selected in the Tasks pane.
func retryRunSetup(t *testing.T) *actRig {
	t.Helper()
	r := actModel(t, actStore(t))
	r.m.opts.PollInterval = time.Millisecond
	actSelectTask(t, r, "g1/b")
	return r
}

// retryRunRetries fails unless exactly one `mill task retry g1/b` was started.
func retryRunRetries(t *testing.T, f *FakeRunner) {
	t.Helper()
	if got := starts(f); len(got) != 1 || !slices.Equal(got[0], []string{"task", "retry", "g1/b"}) {
		t.Errorf("starts = %q, want one task retry g1/b", got)
	}
}

// retryRunNoDetached fails when a detached run was started.
func retryRunNoDetached(t *testing.T, f *FakeRunner) {
	t.Helper()
	if got := detachedStarts(f); len(got) != 0 {
		t.Errorf("detached starts = %+v, want none", got)
	}
}

// retryRunStatusLine returns the dashboard's status line (above the key help).
func retryRunStatusLine(m *Model) string {
	lines := dashLines(m)
	if len(lines) < 2 {
		return ""
	}
	return lines[len(lines)-2]
}

func TestRetryBlockedGoalTaskStartsItsGoalRun(t *testing.T) {
	t.Parallel()
	r := retryRunSetup(t)
	drain(r.m, press(r.m, "r"))
	retryRunRetries(t, r.f)
	root := r.m.opts.Paths.Root
	got := detachedStarts(r.f)
	wantLog := filepath.Join(root, ".mill", "runs", "g1-run.log")
	if len(got) != 1 || !slices.Equal(got[0].Args, []string{"run", "g1"}) || got[0].LogPath != wantLog || got[0].Dir != root {
		t.Errorf("detached starts = %+v, want one of run g1 in %s logging to %s", got, root, wantLog)
	}
	want := "retried g1/b; started mill run g1 in the background; log .mill/runs/g1-run.log"
	if s := retryRunStatusLine(r.m); s != want {
		t.Errorf("status line = %q, want %q\n%s", s, want, screen(r.m))
	}
}

func TestRetryWithSchedulerRunningStartsNoSecondRun(t *testing.T) {
	t.Parallel()
	r := retryRunSetup(t)
	paths := r.m.opts.Paths
	if err := os.MkdirAll(filepath.Dir(paths.RunLock), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
	drain(r.m, press(r.m, "r"))
	retryRunRetries(t, r.f)
	retryRunNoDetached(t, r.f)
	want := "retried g1/b; the running mill run picks it up"
	if s := retryRunStatusLine(r.m); s != want {
		t.Errorf("status line = %q, want %q\n%s", s, want, screen(r.m))
	}
}

func TestRetryThatFailsStartsNoRun(t *testing.T) {
	t.Parallel()
	r := retryRunSetup(t)
	r.f.Script(FakeResult{Stderr: "mill task retry: g1/b is still blocked\n", Code: 1}, "task", "retry", "g1/b")
	drain(r.m, press(r.m, "r"))
	retryRunRetries(t, r.f)
	retryRunNoDetached(t, r.f)
	if v := screen(r.m); !strings.Contains(v, "✗ mill task retry g1/b") || strings.Contains(v, "retried g1/b") {
		t.Errorf("the screen does not show the failed retry alone:\n%s", v)
	}
}

// TestRetryOfFlakyHeldTaskStartsTheRunThatGatesIt: `mill task retry` of a held task runs no
// gate but hands the task to `mill run g1`, which the dashboard starts.
func TestRetryOfFlakyHeldTaskStartsTheRunThatGatesIt(t *testing.T) {
	t.Parallel()
	r := retryRunSetup(t)
	line := "Retrying g1/b without a new attempt: it is ready; start (or join with) `mill run g1`, which gates and publishes it."
	r.f.Script(FakeResult{Stdout: line + "\n"}, "task", "retry", "g1/b")
	drain(r.m, press(r.m, "r"))
	retryRunRetries(t, r.f)
	if got := detachedStarts(r.f); len(got) != 1 || !slices.Equal(got[0].Args, []string{"run", "g1"}) {
		t.Errorf("detached starts = %+v, want one of run g1", got)
	}
}

func TestRetryStandaloneTaskStartsNoTaskRetryNorRun(t *testing.T) {
	t.Parallel()
	inBothViews(t, 2, plainModel, func(t *testing.T, m *Model, f *FakeRunner) {
		f.Script(FakeResult{Stdout: taskShowJSON(t, spec("solo"), 1, 0.5)}, "task", "show", "solo", "--json")
		drain(m, press(m, "r"))
		for _, s := range starts(f) {
			if len(s) >= 2 && s[0] == "task" && s[1] == "retry" {
				t.Errorf("starts = %q, want no task retry", starts(f))
			}
		}
		if args := lastStarted(t, f); len(args) < 3 || !slices.Equal(args[:3], []string{"task", "run", "--file"}) {
			t.Errorf("args = %q, want task run --file <spec> --retry", args)
		}
		retryRunNoDetached(t, f)
	})
}
