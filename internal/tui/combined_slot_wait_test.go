package tui

import (
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// cswStart records a check that started after a finished green check, run by runner, and
// holding no claims, as while it waits for a gate slot.
func cswStart(t *testing.T, s *store.Store, runner store.Claimer) {
	t.Helper()
	tcrEvent(t, s, "combined-checked", map[string]any{
		"branches": []string{"g1/a", "g1/b", "g1/c"}, "result": "green", "verdict": "green",
		"log_dir": t.TempDir(), "started_at": clock.Add(-time.Hour)})
	tcrEvent(t, s, "combined-started", map[string]any{
		"tasks": []string{"g1/a", "g1/b", "g1/c"}, "goals": []string{"g1"}, "branch_count": 3,
		"base": "abc", "log_dir": t.TempDir(), "started_at": clock.Add(-2 * time.Minute),
		"owner": runner.Owner, "pid": runner.PID, "command": runner.Command, "executable": runner.Executable})
}

func TestCombinedRowShowsCheckWaitingForSlotRunning(t *testing.T) {
	t.Parallel()
	s := rpcStore(t, clock)
	cswStart(t, s, store.NewClaimerFor("keep", rpcArgs))
	m := tcrModel(t, s, clock)
	row := tcrRow(m)
	for _, want := range []string{"3 branches", "starting 2m"} {
		if !strings.Contains(row, want) {
			t.Errorf("combined row = %q, want %q in it: the check runs while it waits for a slot\n%s", row, want, screen(m))
		}
	}
	if strings.Contains(row, "green") {
		t.Errorf("combined row = %q shows the previous check's result as current\n%s", row, screen(m))
	}
}

func TestCombinedRowShowsResultWhenStartedCheckProcessIsGone(t *testing.T) {
	t.Parallel()
	s := rpcStore(t, clock)
	// Another process runs this pid's mill command: the process that started the check is gone.
	gone := store.NewClaimerFor("keep", []string{"/x/mill", "sync"})
	gone.Owner = "1-gone-1"
	cswStart(t, s, gone)
	m := tcrModel(t, s, clock)
	if row := tcrRow(m); !strings.Contains(row, "3 branches  green") || strings.Contains(row, "starting") {
		t.Errorf("combined row = %q, want the previous green result: the started check's process is gone\n%s", row, screen(m))
	}
}
