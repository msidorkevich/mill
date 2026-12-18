package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// rwPlan is a one-task goal: a writes w.txt.
const rwPlan = `{
  "goal": "Watch",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write w.txt", "acceptance": ["w.txt exists"],
     "checks": ["test -f w.txt"], "owns": ["w.txt"], "depends_on": [], "size": "S"}
  ]
}`

// rwRepo makes a repo with publish = "auto", a bare remote and rwPlan approved as g2. extraCfg
// is appended to the config.
func rwRepo(t *testing.T, extraCfg string) (root, bare string) {
	t.Helper()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `}}`
	root = goalRepo(t, script, "publish = \"auto\"\n"+extraCfg)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	return root, addRemote(t, root)
}

// rwSleep waits a millisecond or until ctx is done, like env.keepWait.
func rwSleep(ctx context.Context) bool {
	t := time.NewTimer(time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// rwRun runs `mill run` with watching enabled and the given keep wait.
func rwRun(t *testing.T, ctx context.Context, root string, wait func(context.Context, time.Duration) bool, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// rwLockHeld reports whether the repository's run lock is held, taking and releasing it when
// it is free.
func rwLockHeld(t *testing.T, root string) bool {
	t.Helper()
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{})
	if err != nil {
		return true
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	return false
}

func TestRunWatchesUntilGoalLands(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	var intervals []time.Duration
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		intervals = append(intervals, d)
		if waits == 1 {
			if !rwLockHeld(t, root) {
				t.Error("the run lock is free while mill run watches")
			}
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("the run kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, context.Background(), root, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	for _, s := range []string{"Done: all tasks are published or queued to publish",
		"Watching g2 until it lands (every 1m0s); Ctrl-C to stop.", "Landed: g2"} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("output lacks %q:\n%s", s, r.stdout)
		}
	}
	// The goal is kept from its publish on: the end of the work changes nothing.
	if w, d := strings.LastIndex(r.stdout, "Watching g2"), strings.Index(r.stdout, "Done: all tasks"); w > d {
		t.Errorf("the run announces a watch after its work:\n%s", r.stdout)
	}
	if len(intervals) == 0 || intervals[0] != time.Minute {
		t.Errorf("keep waits = %v, want waits of watch_interval 1m", intervals)
	}
	s := openTestStore(t, root)
	g, err := s.GetGoal(context.Background(), "g2")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalLanded {
		t.Errorf("goal g2 = %s, want landed", g.Status)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the run exited")
	}
}

func TestRunNoWatchExitsAfterPublish(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, cfg string
		args      []string
	}{
		{"flag", "", []string{"run", "g2", "--no-watch"}},
		{"config", "watch_after_run = false\n", []string{"run", "g2"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, _ := rwRepo(t, c.cfg)
			wait := func(ctx context.Context, d time.Duration) bool {
				t.Error("mill run waited to watch the goal")
				return false
			}
			r := rwRun(t, context.Background(), root, wait, c.args...)
			if r.code != ExitOK {
				t.Fatalf("run: %+v", r)
			}
			if !strings.Contains(r.stdout, "Done: all tasks are published or queued to publish") {
				t.Errorf("summary does not say the tasks are published:\n%s", r.stdout)
			}
			if strings.Contains(r.stdout, "Watching") {
				t.Errorf("mill run watched the goal:\n%s", r.stdout)
			}
		})
	}
}

func TestRunWatchStopsOnCancelAndReleasesLock(t *testing.T) {
	t.Parallel()
	root, _ := rwRepo(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if !rwLockHeld(t, root) {
			t.Error("the run lock is free while mill run watches")
		}
		if waits == 2 {
			cancel()
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if waits != 2 {
		t.Errorf("keep waits = %d, want 2 (the second cancels)", waits)
	}
	if !strings.Contains(r.stdout, "Watching g2 until it lands") || !strings.Contains(r.stdout, "Stopped watching g2") {
		t.Errorf("output does not show the watch starting and stopping:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "Landed: g2") {
		t.Errorf("the goal landed without a merge:\n%s", r.stdout)
	}
	if rwLockHeld(t, root) {
		t.Fatal("the run lock is still held after the watch stopped")
	}
}

func TestWatchPublishedGoalRunWatchesUntilLanded(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	if r := rwRun(t, context.Background(), root, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("first run: %+v", r)
	}
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("the run kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, context.Background(), root, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run of published goal: %+v", r)
	}
	for _, s := range []string{"Watching g2 until it lands (every 1m0s); Ctrl-C to stop.", "Landed: g2"} {
		if !strings.Contains(r.stdout, s) {
			t.Errorf("output lacks %q:\n%s", s, r.stdout)
		}
	}
	if waits < 1 {
		t.Errorf("keep waits = %d, want at least 1", waits)
	}
}

func TestWatchPublishedGoalNoWatchKeepsAlreadyDoneRefusal(t *testing.T) {
	t.Parallel()
	root, _ := rwRepo(t, "")
	if r := rwRun(t, context.Background(), root, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("first run: %+v", r)
	}
	wait := func(ctx context.Context, d time.Duration) bool {
		t.Error("mill run waited to watch the goal")
		return false
	}
	r := rwRun(t, context.Background(), root, wait, "run", "g2", "--no-watch")
	if r.code != ExitError || !strings.Contains(r.stderr, "already done") {
		t.Errorf("run --no-watch of published goal: %+v", r)
	}
}
