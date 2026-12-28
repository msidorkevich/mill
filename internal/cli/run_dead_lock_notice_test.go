package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// writeDeadLock leaves a lock file with content and no holder.
func writeDeadLock(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(project.PathsAt(root).RunLock, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunDeadLockNoticeNamesPreviousRunAndRuns(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	writeDeadLock(t, root, "424242\ngoal=g9\nrun=old\n")
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	for _, want := range []string{"mill run: the previous run of g9 (pid 424242) stopped at ", " without releasing its lock; starting a new run\n", "goal g1: done"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
}

func TestRunDeadLockNoticeNamesEveryGoal(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	writeDeadLock(t, root, "424242\nrun=old\n")
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "the previous run of every goal (pid 424242) stopped at ") {
		t.Fatalf("run: %+v", r)
	}
}

func TestRunDeadLockNoticeAbsentForReleasedLock(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	writeDeadLock(t, root, "")
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if strings.Contains(r.stdout, "without releasing its lock") {
		t.Errorf("notice printed for a released lock:\n%s", r.stdout)
	}
}

func TestRunDeadLockNoticeFileRecordsRunLogInLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started, release := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	shell := fmt.Sprintf("touch %s; while [ ! -f %s ]; do /bin/sleep 0.02; done", started, release)
	script := `{"tasks": {
  "g1/a": {"implementer": [{"shell": "` + shell + `", "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `
}}`
	root := goalRepo(t, script, "")
	logPath := filepath.Join(dir, "run.log")
	getenv := func(k string) string {
		switch k {
		case store.OpOriginEnv:
			return store.OpOriginAuto
		case "MILL_RUN_LOG":
			return logPath
		}
		return os.Getenv(k)
	}
	done, end := swuGo("mill run returned", func() result {
		return runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Getenv: getenv}, "run", "g1")
	})
	testenv.EventuallyUntil(t, "the worker to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, end)
	_, sc, held, err := runlock.Holder(project.PathsAt(root).RunLock)
	if err != nil || !held || sc.Log != logPath {
		t.Errorf("Holder = scope %+v held %v err %v, want Log %q", sc, held, err, logPath)
	}
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := testenv.Receive(t, "the run to finish", done); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
}
