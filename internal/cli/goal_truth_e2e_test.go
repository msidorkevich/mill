//go:build e2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// gteScript is the fake script of g1: g1/a's agent fails when fail is set, and otherwise waits
// for the first line on fifo before it writes w.txt. g1/b has a plain script.
func gteScript(fail bool, fifo string) string {
	step := `{"shell": "read line < '` + fifo + `'", "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}}`
	if fail {
		step = `{"error": "the agent crashed"}`
	}
	return `{"tasks": {
  "g1/a": {"implementer": [` + step + `],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": ` + taskSteps(`{"x.txt": "x\n"}`) + `}}`
}

// gteRepo makes a repo with publish = "auto", a bare remote and rwaChainPlan approved as g1.
// The agent of g1/a fails, so g1/a blocks after its one attempt. The fifo (returned) is made
// in a temporary directory.
func gteRepo(t *testing.T) (root, bare, fifo string) {
	t.Helper()
	fifo = filepath.Join(t.TempDir(), "go")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	script := gteScript(true, fifo)
	root = gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
max_parallel = 2
publish = "auto"
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwaChainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, addRemote(t, root), fifo
}

// gteShow returns the text of `mill goal show g1`.
func gteShow(t *testing.T, root string) string {
	t.Helper()
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show g1: %+v", r)
	}
	return r.stdout
}

// gteShowStatus returns the goal status `mill goal show` prints in out ("" when it has none).
func gteShowStatus(out string) string {
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) >= 2 && f[0] == "status" {
			return f[1]
		}
	}
	return ""
}

func TestGoalTruthE2EResumedGoalStaysWatchedAndShownRunning(t *testing.T) {
	t.Parallel()
	root, bare, fifo := gteRepo(t)
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()

	out, errb := &blockedUpBuffer{}, &blockedUpBuffer{}
	env := Env{Stdout: out, Stderr: errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		MergeWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		RunWatch:  true}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out.String(), errb.String())
		}
	})
	done, end := swuGo("mill run g1 returned", func() result {
		code := Run(ctx, env, []string{"run", "g1"})
		return result{code: code, stdout: out.String(), stderr: errb.String()}
	})
	s := openTestStore(t, root)
	status := func(id string) string {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status
	}

	// liveRun returns the live `mill run` row of the run's own record. With id 0 it is the
	// only live row (the goal is out of the watch); otherwise it must be the row id.
	liveRun := func(id int64) store.KeeperWatch {
		t.Helper()
		var live []store.KeeperWatch
		for _, w := range cwrWatches(t, root) {
			if w.Command == "run" && w.StoppedAt.IsZero() && w.Live && (id == 0 || w.ID == id) {
				live = append(live, w)
			}
		}
		if id == 0 && len(live) != 1 || id != 0 && len(live) == 0 {
			t.Fatalf("keeper_watches has %d live run rows (want the run's own record %d): %+v", len(live), id, cwrWatches(t, root))
		}
		return live[0]
	}
	// goalRows returns the live per-goal rows (not the run's own) of g1.
	goalRows := func(own int64) []store.KeeperWatch {
		var rows []store.KeeperWatch
		for _, w := range cwrWatches(t, root) {
			if w.ID != own && w.GoalID == "g1" && w.StoppedAt.IsZero() && w.Live {
				rows = append(rows, w)
			}
		}
		return rows
	}

	// Stage 1: g1/a blocked on the runner failure; the goal is out of the watch and shows blocked.
	testenv.EventuallyUntil(t, "g1/a to block on the runner failure", func() bool {
		return status("g1/a") == store.TaskBlocked
	}, end)
	own := liveRun(0).ID
	testenv.EventuallyUntil(t, "mill goal show g1 to print blocked", func() bool {
		return gteShowStatus(gteShow(t, root)) == "blocked"
	}, end)
	if rows := goalRows(own); len(rows) != 0 {
		t.Errorf("a blocked goal has live per-goal watch rows: %+v", rows)
	}
	liveRun(own)

	// Stage 2: the operator fixes the agent and retries g1/a; the run claims it and the goal shows running.
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(gteScript(false, fifo)), 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "task", "retry", "g1/a"); r.code != ExitOK {
		t.Fatalf("task retry g1/a: %+v", r)
	}
	testenv.EventuallyUntil(t, "g1/a to be claimed by the run", func() bool {
		return status("g1/a") == store.TaskRunning
	}, end)
	shown := gteShow(t, root)
	if got := gteShowStatus(shown); got != "running" {
		t.Errorf("mill goal show g1 while g1/a runs prints status %q, want running:\n%s", got, shown)
	}
	liveRun(own)

	// Stage 3: g1/a finishes; one live per-goal row covers g1 and its pass times advance.
	f, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	testenv.EventuallyUntil(t, "g1/a to be published", func() bool {
		return status("g1/a") == store.TaskPublished
	}, end)
	var last time.Time
	testenv.EventuallyUntil(t, "exactly one live per-goal row of g1 with an ended pass", func() bool {
		rows := goalRows(own)
		if len(rows) > 1 {
			t.Fatalf("more than one live per-goal row of g1: %+v", rows)
		}
		if len(rows) == 1 && !rows[0].PassEndedAt.IsZero() {
			last = rows[0].PassEndedAt
			return true
		}
		return false
	}, end)
	liveRun(own)
	testenv.EventuallyUntil(t, "the per-goal row's pass times to advance", func() bool {
		rows := goalRows(own)
		if len(rows) != 1 {
			t.Fatalf("want exactly one live per-goal row of g1, have %+v", rows)
		}
		return rows[0].PassEndedAt.After(last)
	}, end)
	liveRun(own)
	if shown := gteShow(t, root); gteShowStatus(shown) == "blocked" {
		t.Errorf("mill goal show g1 after g1/a was published still says blocked:\n%s", shown)
	}

	// Stage 4: g1/a lands; the goal is not blocked.
	mergeReview(t, forge(t, bare), "g1/a")
	testenv.EventuallyUntil(t, "g1/a to land", func() bool {
		return status("g1/a") == store.TaskLanded
	}, end)
	if shown := gteShow(t, root); gteShowStatus(shown) == "blocked" {
		t.Errorf("mill goal show g1 after g1/a landed says blocked:\n%s", shown)
	}
	liveRun(own)

	cancel()
	r := testenv.ReceiveUntil(t, "the run's end after the cancel", done, end)
	if strings.Contains(r.stdout, "no such watch") || strings.Contains(r.stderr, "no such watch") {
		t.Errorf("the run reports a write to a missing watch row:\nstdout:\n%s\nstderr:\n%s", r.stdout, r.stderr)
	}
}
