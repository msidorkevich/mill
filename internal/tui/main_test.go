package tui

import (
	"os"
	"reflect"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// TestMain hides the operator's herdr and tmux sessions, so no test selects a host from the
// inherited environment and reaches a real herdr or tmux. Tests that need the herdr host set
// HERDR_ENV themselves with a fake herdr first on PATH. It also keeps every git the tests
// start from running background maintenance.
func TestMain(m *testing.M) {
	for _, k := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "TMUX", "TMUX_PANE"} {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

// tickCode is the code of every command tea.Tick returns: asyncSettle skips those, so it does
// not wait out a poll interval and does not loop on the tick chain.
var tickCode = reflect.ValueOf(tea.Tick(time.Hour, func(time.Time) tea.Msg { return nil })).Pointer()

// asyncSettle runs cmd, expands batches and feeds every message but ticks back into m.Update,
// following the commands that returns, until none are left. It skips the wait for a detached
// run's exit (runExitIsWait), which blocks until the test makes the run exit. A tick or poll returns the store
// read as a command; settling it applies the resulting snapshotMsg.
func asyncSettle(m *Model, cmd tea.Cmd) {
	if cmd == nil || reflect.ValueOf(cmd).Pointer() == tickCode || runExitIsWait(cmd) {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			asyncSettle(m, c)
		}
	case tickMsg, nil:
	default:
		_, next := m.Update(msg)
		asyncSettle(m, next)
	}
}

// asyncTick feeds a tick at t to m and settles the read it starts.
func asyncTick(m *Model, t time.Time) {
	_, cmd := m.Update(tickMsg(t))
	asyncSettle(m, cmd)
}
