//go:build unix

package pipeline_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// mglSleepBin returns a link to (or copy of) the test binary named sleep. Started with
// MILL_TEST_LO_SLEEP=1 it sleeps 300s (see leftover_test.go); macOS hides the environment of
// Apple platform binaries such as /bin/sleep from ps, so the gate's marker reap needs a
// non-Apple binary.
func mglSleepBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	if os.Link(exe, bin) == nil {
		return bin
	}
	testenv.CopyExecutable(t, bin, exe)
	return bin
}

// mglBackground returns a shell command that starts `sleep 300` in a new process group,
// writes its pid to dir/pid and waits, with no time limit, until it runs, then passes.
func mglBackground(t *testing.T, dir string) string {
	t.Helper()
	return "MILL_TEST_LO_SLEEP=1 MILL_TEST_LO_READY=" + testenv.Quote(filepath.Join(dir, "ready")) + " " +
		testenv.PgrunPrefix() + " " + testenv.Quote(mglSleepBin(t)) + " 300 >/dev/null 2>&1 & echo $! > " +
		testenv.Quote(filepath.Join(dir, "pid")) + "; " + testenv.WaitForFileUntilGoneScript(dir, "ready")
}

// mglAssertGone waits until the pid in dir/pid no longer exists. If it is still there when
// the test ends, the test kills it.
func mglAssertGone(t *testing.T, dir string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatalf("the merge check did not record the background pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	gone := false
	t.Cleanup(func() {
		if gone {
			return
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill leftover %d: %v", pid, err)
		}
	})
	testenv.Eventually(t, fmt.Sprintf("leftover process %d to be gone after the merge check", pid), func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
	gone = true
}

func TestMergeCheckLeftoverIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cmd := mglBackground(t, dir)
	e := mergeCheckSetup(t, cmd, runner.FakeScript{Tasks: map[string]runner.Script{
		"a": mcTask(map[string]string{"pkg/a.go": "package pkg\n\ntype hookA struct{}\n"}),
		"b": mcTask(map[string]string{"pkg/b.go": "package pkg\n\ntype hookB struct{}\n"}),
	}})
	// The reap grace stays the default: a leftover still there when it is over gets SIGKILL,
	// so however late that happens the leftover ends the same way.
	e.p.ReapPoll = time.Millisecond
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}
	if out := e.run(t, "b"); out.Status != store.TaskVerified {
		t.Fatalf("b = %+v, want verified\n%s", out, e.out)
	}
	mglAssertGone(t, dir)
	line := e.id("b") + " merge check: killed 1 leftover process(es) started by the gate: sleep"
	if !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
	evs := e.events(t, "b", "leftover_killed")
	if len(evs) != 1 {
		t.Fatalf("leftover_killed events of b = %s, want 1", evs)
	}
	var ev map[string]any
	if err := json.Unmarshal(evs[0], &ev); err != nil {
		t.Fatal(err)
	}
	cmds, _ := ev["commands"].([]any)
	if ev["role"] != "gate" || ev["phase"] != "merge check" || ev["cmd"] != cmd || len(cmds) != 1 || cmds[0] != "sleep" {
		t.Fatalf("leftover_killed event = %s, want the merge check's sleep", evs[0])
	}
	if len(e.events(t, "a", "leftover_killed")) != 0 {
		t.Error("a, merge-checked with no sibling, has a leftover_killed event")
	}
	e.assertNoMergeCheckWorktree(t)
}
