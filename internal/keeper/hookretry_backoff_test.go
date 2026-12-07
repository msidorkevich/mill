package keeper

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// The store of setup records every event at the Unix epoch, so every hook failure happened at
// backoffEpoch and the injected pass clock says how long ago that was.
var backoffEpoch = time.Unix(0, 0)

// backoffPass runs a pass at backoffEpoch+at and returns its result and output.
func backoffPass(t *testing.T, e *env, at time.Duration) (Result, string) {
	t.Helper()
	e.o.Now = func() time.Time { return backoffEpoch.Add(at) }
	e.out.Reset()
	res := e.pass(t)
	return res, e.out.String()
}

// backoffDeferred is the line a pass prints for a retry of g1/a not due before next.
func backoffDeferred(n int, next time.Duration) string {
	return taskID + ": publish hook failed " + strconv.Itoa(n) + " times with the same error; next retry after " +
		backoffEpoch.Add(next).Local().Format("15:04:05")
}

// backoffExpect runs a pass at at and checks whether it retried the hook of g1/a, and, when
// it did not, that it printed when the next retry is due after failures identical failures.
func backoffExpect(t *testing.T, e *env, at time.Duration, retried bool, failures int, next time.Duration) {
	t.Helper()
	before := hookOrderRuns(t, e)
	res, out := backoffPass(t, e, at)
	runs := hookOrderRuns(t, e) - before
	if retried {
		if len(res.HookRetries) != 1 || res.HookRetries[0].TaskID != taskID || runs != 1 {
			t.Fatalf("pass at %s: retries = %+v, %d hook runs; want one retry\n%s", at, res.HookRetries, runs, out)
		}
		return
	}
	if len(res.HookRetries) != 0 || runs != 0 {
		t.Fatalf("pass at %s: retries = %+v, %d hook runs; want the retry deferred\n%s", at, res.HookRetries, runs, out)
	}
	if want := backoffDeferred(failures, next); !strings.Contains(out, want+"\n") {
		t.Fatalf("pass at %s: output lacks %q:\n%s", at, want, out)
	}
}

func TestHookRetryBacksOffAfterIdenticalFailures(t *testing.T) {
	t.Parallel()
	e := hookRetrySetup(t, 100) // publish: 1 failure

	backoffExpect(t, e, 0, true, 0, 0)                            // 2 identical failures
	backoffExpect(t, e, 30*time.Second, false, 2, time.Minute)    // 1m after the 2nd
	backoffExpect(t, e, 61*time.Second, true, 0, 0)               // 3 identical failures
	backoffExpect(t, e, 4*time.Minute, false, 3, 5*time.Minute)   // 5m after the 3rd
	backoffExpect(t, e, 5*time.Minute+time.Second, true, 0, 0)    // 4 identical failures
	backoffExpect(t, e, 14*time.Minute, false, 4, 15*time.Minute) // 15m after the 4th
	backoffExpect(t, e, 15*time.Minute+time.Second, true, 0, 0)   // 5 identical failures
	backoffExpect(t, e, 14*time.Minute, false, 5, 15*time.Minute) // and 15m after each later one
	backoffExpect(t, e, 16*time.Minute, true, 0, 0)
}

func TestHookRetryWithDifferentReasonRunsOnNextPass(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	counter := filepath.Join(t.TempDir(), "runs")
	e.o.Cfg.HookTimeout = config.Duration{Duration: 30 * time.Second}
	// Every run fails with its own reason.
	e.o.Cfg.OnPublish = `n=$(cat '` + counter + `' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '` + counter + `'; echo "gh: failure $n"; exit 2`
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		res, out := backoffPass(t, e, time.Duration(i)*time.Second)
		if len(res.HookRetries) != 1 || res.HookRetries[0].Reason == "" {
			t.Fatalf("pass %d: retries = %+v, want one failed retry\n%s", i+1, res.HookRetries, out)
		}
		if strings.Contains(out, "next retry after") {
			t.Fatalf("pass %d deferred a retry whose last failure differs from the one before:\n%s", i+1, out)
		}
	}
}

// A task whose review merged after the sync (here: from the publish hook of another task
// published in the same pass) is landed by the pass, not retried, while the other task's
// publish hook keeps failing.
func TestHookRetryPassLandsMergedTaskWhileAnotherHookKeepsFailing(t *testing.T) {
	t.Parallel()
	const other = "g1/b"
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "b", Title: "Task b", Kind: "implement", Spec: "write b",
		Acceptance: []string{"b exists"}, Owns: []string{"b.txt"}, Size: "S"})
	ctx := context.Background()
	s := e.o.Store
	e.o.Now = func() time.Time { return backoffEpoch }
	e.o.Cfg.HookTimeout = config.Duration{Duration: 30 * time.Second}
	e.o.Cfg.OnPublish = `echo "gh: auth failed"; exit 2`
	if _, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	if _, failed := hookRetryFailure(t, e); !failed {
		t.Fatal("the publish hook of g1/a did not fail")
	}
	pub := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))

	wt := filepath.Join(t.TempDir(), "b")
	name := "mill/" + other
	git(t, e.root, "worktree", "add", "-q", "-b", name, wt, e.base)
	head := writeCommit(t, wt, "b.txt", "b\n", "work on b")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: other, Name: name, Base: "main", BaseSHA: e.base, StartSHA: e.base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if aid, err := s.StartAttempt(ctx, other, 1, "implementer"); err != nil {
		t.Fatal(err)
	} else if err := s.FinishAttempt(ctx, aid, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-verdict", "g1", other, map[string]any{"attempt": 1, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, other, store.TaskVerified)
	if err := s.ApproveTask(ctx, other, 1); err != nil {
		t.Fatal(err)
	}
	// The review of g1/a merges while the queue publishes g1/b, after the pass's sync; the
	// hook fails every time.
	e.o.Cfg.OnPublish = `git --git-dir='` + e.bare + `' update-ref refs/heads/main ` + pub + `; echo "gh: auth failed"; exit 2`

	res := e.pass(t)
	if len(res.Queue.Published) != 1 || res.Queue.Published[0].TaskID != other {
		t.Fatalf("queue = %+v, want %s published\n%s", res.Queue, other, e.out)
	}
	if !mergeRecheckLanded(res, taskID) {
		t.Fatalf("landed = %+v, want %s\n%s", res.Sync.Landed, taskID, e.out)
	}
	if tk := mergeRecheckStatus(t, s, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s (%s), want landed", taskID, tk.Status, tk.Reason)
	}
	for _, r := range res.HookRetries {
		if r.TaskID == taskID {
			t.Fatalf("retries = %+v, want none of the landed %s\n%s", res.HookRetries, taskID, e.out)
		}
	}
	if n := hookOrderRuns(t, e); n != 1 {
		t.Errorf("%s: %d hook runs, want only its publish", taskID, n)
	}

	// The next pass retries the hook of g1/b, which fails again; g1/a stays landed.
	res = e.pass(t)
	if len(res.HookRetries) != 1 || res.HookRetries[0].TaskID != other || res.HookRetries[0].OK {
		t.Fatalf("retries = %+v, want one failed retry of %s\n%s", res.HookRetries, other, e.out)
	}
	if tk := mergeRecheckStatus(t, s, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s, want landed", taskID, tk.Status)
	}
}
