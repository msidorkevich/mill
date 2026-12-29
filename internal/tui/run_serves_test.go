package tui

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
)

// trsOpen holds a run lock with sc in a temporary repo and opens the dashboard on it.
func trsOpen(t *testing.T, sc runlock.Scope) (*Model, string) {
	t.Helper()
	root := t.TempDir()
	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	l, err := runlock.AcquireScoped(paths.RunLock, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Release() })
	opts := dashOptions(t, tprStore(t))
	opts.Paths = paths
	return dashModel(t, opts, 240), root
}

func trsPid() string { return "pid " + strconv.Itoa(os.Getpid()) }

func TestRunServesGoalShowsPidAndStart(t *testing.T) {
	t.Parallel()
	started := time.Date(2026, 5, 1, 9, 30, 0, 0, time.UTC)
	m, _ := trsOpen(t, runlock.Scope{Goal: "g159", Started: started})
	want := "run: " + trsPid() + " serves g159 (started " + started.Local().Format("15:04") + ")"
	if got := screen(m); !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}

func TestRunServesJoinedGoalIsListedInTheRunsLine(t *testing.T) {
	t.Parallel()
	m, _ := trsOpen(t, runlock.Scope{Goal: "g159", Joined: []string{"g160"}})
	want := "run: " + trsPid() + " serves g159, g160"
	if got := screen(m); !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}

func TestRunServesEveryGoalNamesRepository(t *testing.T) {
	t.Parallel()
	m, root := trsOpen(t, runlock.Scope{})
	want := "run: " + trsPid() + " serves every goal of " + root
	if got := screen(m); !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}

func TestRunServesTaskRunIsNotShownAsServingGoals(t *testing.T) {
	t.Parallel()
	m, _ := trsOpen(t, runlock.Scope{Goal: "g159", Task: "g159/t1"})
	if got := screen(m); strings.Contains(got, "run:") || strings.Contains(got, "serves") {
		t.Errorf("task run shown as serving goals:\n%s", got)
	}
}

func TestRunServesUnreadableLockShowsErrorLine(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	paths := project.PathsAt(root)
	// A directory in place of the lock file cannot be probed.
	if err := os.MkdirAll(filepath.Join(paths.RunLock, "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(paths.MillDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(paths.MillDir, 0o755) })
	if _, err := os.Stat(paths.RunLock); err == nil {
		t.Skip("run lock is readable here (running as root?)")
	}
	opts := dashOptions(t, tprStore(t))
	opts.Paths = paths
	want := "✗ reading the run lock of " + root + " failed:"
	if got := screen(dashModel(t, opts, 240)); !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}
