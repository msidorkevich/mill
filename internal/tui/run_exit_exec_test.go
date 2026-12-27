//go:build unix

package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runExitExecLine is the line the script prints to stderr before it exits.
const runExitExecLine = "mill run: hook_env names GITHUB_TOKEN, which is not set in this shell; export GITHUB_TOKEN=..."

// runExitExecScript writes an executable that prints runExitExecLine to stderr and exits 1.
func runExitExecScript(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mill")
	body := "#!/bin/sh\necho '" + runExitExecLine + "' >&2\nexit 1\n"
	testenv.WriteExecutable(t, path, []byte(body))
	return path
}

// runExitExecModel builds a dashboard whose runner starts the script as a real detached
// process in the dashboard's repository. missing is its MissingHookEnv (nil: none).
func runExitExecModel(t *testing.T, missing func(string) ([]string, error)) *actRig {
	t.Helper()
	root := t.TempDir()
	r := &actRig{f: NewFakeRunner(), needs: &atomic.Int32{}, items: &atomic.Pointer[[]needs.Item]{}}
	items := runGoalItems()
	r.items.Store(&items)
	opts := dashOptions(t, actStore(t))
	opts.Paths = project.PathsAt(root)
	opts.Runner = &ExecRunner{Exe: runExitExecScript(t), Dir: root}
	opts.PollInterval = time.Hour
	opts.MissingHookEnv = missing
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		r.needs.Add(1)
		return *r.items.Load(), nil
	}
	r.m = dashModel(t, opts, 400)
	return r
}

// runExitExecRun presses R on the run-goal item of g1 and runs the returned commands until the
// run's exit arrives, feeds it to the model and returns the pid of the run.
func runExitExecRun(t *testing.T, r *actRig) int {
	t.Helper()
	runGoalSelect(t, r, needs.KindRunGoal)
	wait := runExitOneWait(t, r.m, press(r.m, "R"))
	got := make(chan tea.Msg, 1)
	go func() { got <- wait() }()
	msg := testenv.Receive(t, "the run's exit", got)
	if _, ok := msg.(detachedExitMsg); !ok {
		t.Fatalf("the wait yielded %T, want detachedExitMsg", msg)
	}
	_, next := r.m.Update(msg)
	drain(r.m, next)
	entries := r.m.cmds.entries
	if len(entries) == 0 || entries[len(entries)-1].pid == 0 {
		t.Fatalf("the output panel has no detached run with a pid: %+v", entries)
	}
	return entries[len(entries)-1].pid
}

func TestRunExitExecReportsRealChildThatExitsAtStart(t *testing.T) {
	r := runExitExecModel(t, nil)
	pid := runExitExecRun(t, r)

	want := "mill run g1 exited with code 1: " + runExitExecLine + "; log .mill/runs/g1-run.log"
	if s := actStatus(r.m); s != "✗ "+want {
		t.Errorf("status line = %q, want %q", s, "✗ "+want)
	}
	items := runExitItems(r.m)
	if len(items) != 1 || !strings.Contains(items[0].What, runExitExecLine) || !strings.Contains(items[0].What, "g1-run.log") {
		t.Errorf("Needs you = %+v, want one failed run naming the hook_env error and the log", r.m.needs.items)
	}
	if v := screen(r.m); !strings.Contains(v, "fix the cause and press R") {
		t.Errorf("the Needs you pane does not list the failed run:\n%s", v)
	}
	if p := r.m.cmds.render(0, 0); !strings.Contains(p, "✗ "+want) {
		t.Errorf("output panel lacks %q:\n%s", "✗ "+want, p)
	}

	var ws syscall.WaitStatus
	if _, err := syscall.Wait4(pid, &ws, syscall.WNOHANG, nil); !errors.Is(err, syscall.ECHILD) {
		t.Errorf("Wait4(%d) error = %v, want ECHILD: the child is not reaped", pid, err)
	}
}

func TestRunExitExecShowsHookEnvWarningInHeader(t *testing.T) {
	var root string
	r := runExitExecModel(t, func(dir string) ([]string, error) {
		return []string{"GITHUB_TOKEN"}, nil
	})
	root = r.m.opts.Paths.Root
	runExitExecRun(t, r)
	if v := screen(r.m); !strings.Contains(v, "hook_env names GITHUB_TOKEN ("+root+")") {
		t.Errorf("the header lacks the hook_env warning:\n%s", v)
	}
}
