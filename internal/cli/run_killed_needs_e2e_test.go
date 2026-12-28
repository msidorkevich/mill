//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// killedRunRootEnv names the repository the helper process runs `mill run g1` in. Unset, the
// helper test does nothing.
const killedRunRootEnv = "MILL_TEST_KILLED_RUN_ROOT"

// killedRunMarker is the line the helper prints before it starts the run, so the run log has
// content whatever mill prints before the worker blocks.
const killedRunMarker = "killed-run helper: starting mill run g1"

// TestKilledRunHelperProcess is the child of TestKilledRunIsReportedAsStoppedInNeeds: with
// killedRunRootEnv set it runs `mill run g1` in that repository, its output going to the
// process's stdout (the run log). Without it the test does nothing.
func TestKilledRunHelperProcess(t *testing.T) {
	root := os.Getenv(killedRunRootEnv)
	if root == "" {
		return
	}
	fmt.Println(killedRunMarker)
	getenv := func(k string) string {
		if k == store.OpOriginEnv {
			return store.OpOriginAuto
		}
		return os.Getenv(k)
	}
	code := Run(context.Background(), Env{Stdout: os.Stdout, Stderr: os.Stdout, Dir: root,
		SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Getenv: getenv}, []string{"run", "g1"})
	t.Fatalf("mill run g1 returned %d; the parent test should have killed it first", code)
}

func TestKilledRunIsReportedAsStoppedInNeeds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stop := filepath.Join(dir, "stop")
	barriers := []string{filepath.Join(dir, "barrier-a"), filepath.Join(dir, "barrier-b")}
	// g1/a and g1/b run in parallel; both block, so the kill finds each worker recorded and
	// running rather than half-way through preparing its worktree.
	blocking := func(barrier, file string) string {
		shell := fmt.Sprintf("touch %s; while [ ! -f %s ]; do /bin/sleep 0.02; done", barrier, stop)
		return `{"implementer": [{"shell": "` + shell + `", "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"` + file + `": "x\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	}
	script := `{"tasks": {
  "g1/a": ` + blocking(barriers[0], "a.txt") + `,
  "g1/b": ` + blocking(barriers[1], "b.txt") + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `
}}`
	root := goalRepo(t, script, "")
	// The worker shell outlives the killed child; the stop file ends it.
	t.Cleanup(func() {
		if err := os.WriteFile(stop, nil, 0o644); err != nil {
			t.Errorf("write stop file: %v", err)
		}
	})

	logPath := filepath.Join(dir, "run.log")
	logFile, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	child := exec.Command(os.Args[0], "-test.run=^TestKilledRunHelperProcess$")
	child.Env = append(os.Environ(), killedRunRootEnv+"="+root, "MILL_RUN_LOG="+logPath)
	child.Stdout, child.Stderr = logFile, logFile
	if err := testenv.StartRetry(child); err != nil {
		t.Fatal(err)
	}
	exited, gone := swuGo(fmt.Sprintf("the helper process %d exited", child.Process.Pid), child.Wait)
	killed := false
	t.Cleanup(func() {
		if !killed {
			if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Errorf("kill helper: %v", err)
			}
			<-exited
		}
	})

	for _, barrier := range barriers {
		testenv.EventuallyUntil(t, "the child's worker to write "+filepath.Base(barrier), func() bool {
			_, err := os.Stat(barrier)
			return err == nil
		}, gone)
	}
	pid, sc, held, err := runlock.Holder(project.PathsAt(root).RunLock)
	if err != nil || !held || pid != child.Process.Pid || sc.Log != logPath {
		t.Fatalf("Holder = pid %d scope %+v held %v err %v, want held by pid %d with log %q",
			pid, sc, held, err, child.Process.Pid, logPath)
	}

	if err := child.Process.Signal(syscall.SIGKILL); err != nil {
		t.Fatalf("SIGKILL the helper: %v", err)
	}
	killed = true
	if err := testenv.ReceiveUntil(t, "the killed helper to exit", exited, gone); err == nil {
		t.Fatal("the helper exited cleanly; want it killed")
	}
	if _, _, held, err := runlock.Holder(project.PathsAt(root).RunLock); err != nil || held {
		t.Fatalf("after SIGKILL: held %v err %v, want the lock free", held, err)
	}

	logBytes, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	lastLine := lastNonEmptyLine(string(logBytes))
	if lastLine == "" {
		t.Fatalf("the run log is empty; want at least %q", killedRunMarker)
	}

	r := run(t, root, nil, "needs", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	want := "the run of g1 (pid " + strconv.Itoa(child.Process.Pid) + ") stopped at "
	if !strings.Contains(r.stdout, want) {
		t.Fatalf("needs output missing %q:\n%s", want, r.stdout)
	}
	if !strings.Contains(r.stdout, "   "+lastLine+"\n") {
		t.Errorf("needs output missing the last log line %q:\n%s", lastLine, r.stdout)
	}

	r = run(t, root, nil, "needs", "--json", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("needs --json is not JSON: %v\n%s", err, r.stdout)
	}
	var stopped *needs.Item
	for i, it := range doc.Items {
		if it.Kind == needs.KindRunGoal {
			t.Errorf("needs --json lists a run-goal item %+v; want only run-stopped", it)
		}
		if it.Kind == needs.KindRunStopped && it.GoalID == "g1" {
			stopped = &doc.Items[i]
		}
	}
	if stopped == nil {
		t.Fatalf("needs --json lists no run-stopped item for g1: %+v", doc.Items)
	}
	if !strings.Contains(stopped.What, want) || !strings.Contains(stopped.Reason, lastLine) {
		t.Errorf("run-stopped item = %+v, want What with %q and Reason with %q", *stopped, want, lastLine)
	}

	if err := os.WriteFile(stop, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r = groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("second run: %+v", r)
	}
	notice := "mill run: the previous run of g1 (pid " + strconv.Itoa(child.Process.Pid) + ") stopped at "
	for _, w := range []string{notice, " without releasing its lock; starting a new run\n", "goal g1: done"} {
		if !strings.Contains(r.stdout, w) {
			t.Errorf("second run output missing %q:\n%s", w, r.stdout)
		}
	}
}

// lastNonEmptyLine is the last line of s that is not blank.
func lastNonEmptyLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimRight(lines[i], "\r"); strings.TrimSpace(l) != "" {
			return l
		}
	}
	return ""
}
