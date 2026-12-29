package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// This test runs `mill run` over an approved goal whose tasks are all pending, with the base
// CI recorded red for an older base head by a failing check that names no package, so every
// task is held. No goal has unlanded work, so no keeper pass watches the base: the merge check
// must read it on its own. Once the remote base moves to a head whose status hook reports
// success, the run records that head as not red, clears the base-red wait reasons and starts
// the tasks. Polls take milliseconds and time is injected.

var brpTasks = []string{"g1/a", "g1/b"}

// brpSetup makes a repo with the approved goal g1 (pending tasks g1/a and g1/b), a bare
// remote and a status hook that reports CI failed, by a check whose
// log names no test, at the head written to the returned red-head file and success at every
// other head. The base CI state is recorded red for the current base head. It returns the
// repo root, the remote and the red-head file.
func brpSetup(t *testing.T) (root, bare, redHead string) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}), "max_parallel = 2\n")
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Base red pending",
		schedTask{id: "a", file: "a.txt"}, schedTask{id: "b", file: "b.txt"}))
	bare = addRemote(t, root)
	old := strings.TrimSpace(gitC(t, root, "rev-parse", "HEAD"))

	dir := t.TempDir()
	green, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "success", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	red, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "failure",
		Checks: []hook.StatusCheck{{Name: "build", State: "failure", Summary: "FAIL", Log: "build failed\n"}}})
	if err != nil {
		t.Fatal(err)
	}
	brpWrite(t, filepath.Join(dir, "green.json"), string(green)+"\n")
	brpWrite(t, filepath.Join(dir, "red.json"), string(red)+"\n")
	redHead = filepath.Join(dir, "red-head")
	brpWrite(t, redHead, old)
	script := `in=$(cat); case "$in" in *'"event":"base-status"'*) ;; *) exit 0;; esac
red=$(cat ` + testenv.Quote(redHead) + `)
case "$in" in
  *'"head_sha":"'"$red"'"'*) exec cat ` + testenv.Quote(filepath.Join(dir, "red.json")) + `;;
esac
exec cat ` + testenv.Quote(filepath.Join(dir, "green.json")) + `
`
	testenv.WriteExecutable(t, filepath.Join(dir, "status.sh"), []byte(script))

	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	top := fmt.Sprintf("status = %q\nhook_timeout = %q\n", "sh "+filepath.Join(dir, "status.sh"), runwHookTimeout)
	brpWrite(t, cfgPath, top+string(raw))

	s := openTestStore(t, root)
	if _, err := s.RecordBaseCI(context.Background(), root, store.BaseCI{Branch: "main", HeadSHA: old, State: store.BaseCIRed,
		Checks: []store.BaseCICheck{{Name: "build", Named: false, Tests: []store.BaseCITest{}}}}); err != nil {
		t.Fatal(err)
	}
	return root, bare, redHead
}

func brpWrite(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// brpLand moves the remote's main with a commit pushed from a second clone and returns the
// new head.
func brpLand(t *testing.T, bare string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gitC(t, t.TempDir(), "clone", "-q", "-b", "main", bare, other)
	brpWrite(t, filepath.Join(other, "landed.txt"), "landed\n")
	gitC(t, other, "add", "landed.txt")
	gitC(t, other, "commit", "-q", "-m", "land a task")
	gitC(t, other, "push", "-q", "origin", "HEAD:main")
	return strings.TrimSpace(gitC(t, other, "rev-parse", "HEAD"))
}

// brpAllHeld reports whether every task is pending with a base-red wait reason.
func brpAllHeld(t *testing.T, s *store.Store) bool {
	t.Helper()
	for _, id := range brpTasks {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskPending || !strings.HasPrefix(tk.WaitReason, store.BaseRedWaitPrefix) {
			return false
		}
	}
	return true
}

func TestRunStartsPendingTasksHeldForAStaleRedBase(t *testing.T) {
	t.Parallel()
	root, bare, redHead := brpSetup(t)
	s := openTestStore(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root,
			SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
			// The run keeps watching, so its merge checks run; they come milliseconds apart.
			RunWatch:  true,
			MergeWait: func(ctx context.Context, _ time.Duration) bool { return mergewatch.Wait(ctx, groupBPoll) },
			Now:       func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }}, []string{"run"})
	})
	t.Cleanup(func() {
		cancel()
		runwCleanupReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	})

	// The base is red at its recorded head by a check that names no package: every task waits.
	waitSched(t, r, "every task to wait for the red base", func() bool { return brpAllHeld(t, s) })

	// The remote base moves to a head whose CI is green.
	head := brpLand(t, bare)
	if old, err := os.ReadFile(redHead); err != nil {
		t.Fatal(err)
	} else if string(old) == head {
		t.Fatalf("the new base head %s is the red one", head)
	}

	waitSched(t, r, "every task to leave pending", func() bool {
		for _, id := range brpTasks {
			if st, _ := statusOf(t, s, id); st == store.TaskPending {
				return false
			}
		}
		return true
	})

	b, ok, err := s.BaseCI(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || b.HeadSHA != head || b.State == store.BaseCIRed {
		t.Errorf("base CI = %+v (recorded %v), want head %s not red", b, ok, head)
	}
	for _, id := range brpTasks {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasPrefix(tk.WaitReason, store.BaseRedWaitPrefix) {
			t.Errorf("%s wait reason = %q after the base went green, want the base-red reason cleared", id, tk.WaitReason)
		}
	}
}
