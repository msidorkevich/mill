//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// joinE2ERepo makes a repo with the fan-in goal g1 and the one-task goal g2 (rwPlan), both
// approved. With holdDir set, g1/a's implementer waits until the file "release" exists in
// holdDir (or holdDir is gone), so the g1 run is busy for as long as the test decides.
func joinE2ERepo(t *testing.T, holdDir string) string {
	t.Helper()
	hold := ""
	if holdDir != "" {
		shell, err := json.Marshal(testenv.WaitForFileUntilGoneScript(holdDir, "release"))
		if err != nil {
			t.Fatal(err)
		}
		hold = `"shell": ` + string(shell) + `, `
	}
	script := `{"tasks": {
  "g1/a": {"implementer": [{` + hold + `"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `
}}`
	root := goalRepo(t, script, "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve g2: %+v", r)
	}
	return root
}

// joinE2EEnv is the Env of a run in these tests: millisecond scheduler, task-run and watch
// polls, a fixed clock, and mill itself as the origin.
func joinE2EEnv(out, errb *syncBuffer, root string) Env {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	return Env{Stdout: out, Stderr: errb, Dir: root,
		SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		Now:      func() time.Time { return now },
		Getenv: func(k string) string {
			if k == store.OpOriginEnv {
				return store.OpOriginAuto
			}
			return os.Getenv(k)
		}}
}

// joinE2EWait waits until cond holds, failing with the output at once when end, the end of
// the run that should make it hold, comes first, or when the test binary is about to reach
// its deadline (a guard against a hung run, never what decides the outcome).
func joinE2EWait(t *testing.T, what string, out *syncBuffer, end testenv.End, cond func() bool) {
	t.Helper()
	runwEventuallyUntil(t, what, out.String, end, cond)
}

// joinE2ERequests lists the open goal run requests of run runID.
func joinE2ERequests(t *testing.T, s *store.Store, runID string) []store.GoalRunRequest {
	t.Helper()
	reqs, err := s.GoalRunRequests(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return reqs
}

// joinE2EAttempts counts the attempts of task id in role.
func joinE2EAttempts(t *testing.T, s *store.Store, id, role string) int {
	t.Helper()
	atts, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range atts {
		if a.Role == role {
			n++
		}
	}
	return n
}

func TestJoinedGoalRunsInTheGoalLimitedRun(t *testing.T) {
	t.Parallel()
	holdDir := t.TempDir()
	root := joinE2ERepo(t, holdDir)
	paths := project.PathsAt(root)
	s := openTestStore(t, root)
	ctx := context.Background()

	out, errb := &syncBuffer{}, &syncBuffer{}
	type ended struct {
		code int
		g2a  string // g2/a's status the moment the run returned
		err  error
	}
	var runID string
	var done <-chan ended
	var end testenv.End
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		if err := os.WriteFile(filepath.Join(holdDir, "release"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	done, end = swuGo("mill run g1 returned", func() ended {
		code := Run(ctx, joinE2EEnv(out, errb, root), []string{"run", "g1"})
		task, err := s.GetTask(ctx, "g2/a")
		return ended{code: code, g2a: task.Status, err: err}
	})
	returned := false
	t.Cleanup(func() {
		release()
		if !returned {
			<-done
		}
	})

	// The g1 run holds the lock and is busy with g1/a.
	joinE2EWait(t, "the g1 run to hold the lock with g1/a's implementer running", out, end, func() bool {
		_, sc, held, err := runlock.Holder(paths.RunLock)
		if err != nil {
			t.Fatal(err)
		}
		if !held || sc.Goal != "g1" {
			return false
		}
		runID = sc.RunID
		atts, err := s.Attempts(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range atts {
			if a.Role == "implementer" && a.Status == store.AttemptRunning {
				return true
			}
		}
		return false
	})

	second := groupBRun(t, root, "run", "g2")
	if second.code != ExitOK || !strings.Contains(second.stdout, "goal g2 requested: the running mill run g1 (pid ") {
		t.Fatalf("run g2 while the g1 run holds the lock: %+v", second)
	}
	if strings.Contains(second.stdout, "started") || strings.Contains(second.stdout, "Done:") {
		t.Errorf("run g2 ran a scheduler of its own:\n%s", second.stdout)
	}

	// The first run takes g2 and runs it while g1/a is still held.
	joinE2EWait(t, "g2/a to be verified by the g1 run", out, end, func() bool {
		st, _ := statusOf(t, s, "g2/a")
		return st == store.TaskVerified
	})
	select {
	case e := <-done:
		returned = true
		t.Fatalf("the g1 run exited (code %d) while g1/a was held:\n%s", e.code, out)
	default:
	}
	if reqs := joinE2ERequests(t, s, runID); len(reqs) != 0 {
		t.Errorf("open requests of run %s after g2 was taken = %+v, want none", runID, reqs)
	}
	if _, sc, held, err := runlock.Holder(paths.RunLock); err != nil || !held || !strings.Contains(strings.Join(sc.Joined, ","), "g2") {
		t.Errorf("lock while g2 runs: held %v, scope %+v, err %v; want g2 joined", held, sc, err)
	}

	release()
	e := testenv.ReceiveUntil(t, "the g1 run to return after the release", done, end)
	returned = true
	if e.err != nil {
		t.Fatal(e.err)
	}
	if e.code != ExitOK {
		t.Fatalf("run g1: exit %d\nstdout:\n%s\nstderr:\n%s", e.code, out, errb)
	}
	if e.g2a != store.TaskVerified {
		t.Errorf("g2/a = %s when the g1 run returned, want verified", e.g2a)
	}
	stdout := out.String()
	for _, want := range []string{"goal g2: taken into this run", "g2/a: started", "g2/a: verified",
		"Done: all tasks are verified, on branches mill/g1/*.", "Done: all tasks are verified, on branches mill/g2/*."} {
		if !strings.Contains(stdout, want) {
			t.Errorf("g1 run output lacks %q:\n%s", want, stdout)
		}
	}
	for _, id := range []string{"g1/a", "g1/b", "g1/c", "g2/a"} {
		if st, _ := statusOf(t, s, id); st != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, st)
		}
	}
	// One scheduler ran g2: its task ran once, by the g1 run.
	if n := joinE2EAttempts(t, s, "g2/a", "implementer"); n != 1 {
		t.Errorf("g2/a implementer attempts = %d, want 1", n)
	}
	if strings.Contains(second.stdout, "g2/a") {
		t.Errorf("run g2 reported work on g2/a itself:\n%s", second.stdout)
	}
	if reqs := joinE2ERequests(t, s, runID); len(reqs) != 0 {
		t.Errorf("open requests after the run = %+v, want none", reqs)
	}
	if rwLockHeld(t, root) {
		t.Error("the run lock is still held after the g1 run returned")
	}
}

func TestRequestForEndedRunIsNotTaken(t *testing.T) {
	t.Parallel()
	root := joinE2ERepo(t, "")
	paths := project.PathsAt(root)
	s := openTestStore(t, root)

	// A g1 run that ended: its lock is released with g2's request still recorded.
	l, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	oldRunID := l.RunID()
	if _, err := s.RequestGoalRun(context.Background(), "g2", oldRunID); err != nil {
		t.Fatal(err)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}

	out, errb := &syncBuffer{}, &syncBuffer{}
	code := Run(context.Background(), joinE2EEnv(out, errb, root), []string{"run", "g1"})
	if code != ExitOK {
		t.Fatalf("run g1: exit %d\nstdout:\n%s\nstderr:\n%s", code, out, errb)
	}
	stdout := out.String()
	if want := "goal g2: request made for an earlier run, not taken; run mill run g2"; !strings.Contains(stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, stdout)
	}
	for _, bad := range []string{"g2/a: started", "taken into this run", "Goal g2 requested"} {
		if strings.Contains(stdout, bad) {
			t.Errorf("the new run took the stale request (%q):\n%s", bad, stdout)
		}
	}
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskPending {
		t.Errorf("g2/a = %s, want pending: a request for an ended run is not honoured", st)
	}
	if n := joinE2EAttempts(t, s, "g2/a", "implementer"); n != 0 {
		t.Errorf("g2/a implementer attempts = %d, want 0", n)
	}
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskVerified {
		t.Errorf("g1/c = %s, want verified", st)
	}
	if reqs := joinE2ERequests(t, s, oldRunID); len(reqs) != 0 {
		t.Errorf("stale requests left = %+v, want none: the new run deletes them", reqs)
	}
}

func TestRunGoalAgainstTaskRunStillRefuses(t *testing.T) {
	t.Parallel()
	root := joinE2ERepo(t, "")
	s := openTestStore(t, root)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Task: "adhoc/t"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Release() })

	r := groupBRun(t, root, "run", "g2")
	want := fmt.Sprintf("mill run: a scheduler is already running for this repository (pid %d) for task adhoc/t only", os.Getpid())
	if r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Fatalf("run g2 while a task run holds the lock: %+v\nwant stderr %s", r, want)
	}
	if strings.Contains(r.stdout, "requested") {
		t.Errorf("run g2 reported a request:\n%s", r.stdout)
	}
	if reqs := joinE2ERequests(t, s, l.RunID()); len(reqs) != 0 {
		t.Errorf("requests of the task run = %+v, want none", reqs)
	}
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskPending {
		t.Errorf("g2/a = %s, want pending", st)
	}
}
