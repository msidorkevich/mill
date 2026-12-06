package keeper

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
)

// hookRetrySetup publishes the task with an on_publish hook that fails (exit 2, "gh: auth
// failed") on its first failures runs and then prints a PR URL.
func hookRetrySetup(t *testing.T, failures int) *env {
	t.Helper()
	e := setup(t, "true", runner.Script{})
	counter := filepath.Join(t.TempDir(), "runs")
	e.o.Cfg.HookTimeout = config.Duration{Duration: 30 * time.Second}
	e.o.Cfg.OnPublish = `n=$(cat '` + counter + `' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '` + counter + `'; ` +
		`if [ $n -le ` + strconv.Itoa(failures) + ` ]; then echo "gh: auth failed"; exit 2; fi; echo https://example.test/pr/7`
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	return e
}

// hookRetryFailure is what hook.PublishFailure says of the task now.
func hookRetryFailure(t *testing.T, e *env) (string, bool) {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	reason, failed, err := hook.PublishFailure(evs)
	if err != nil {
		t.Fatal(err)
	}
	return reason, failed
}

func TestHookRetryRunsFailedPublishHookOncePerPassUntilThePROpens(t *testing.T) {
	t.Parallel()
	e := hookRetrySetup(t, 2)
	if _, failed := hookRetryFailure(t, e); !failed {
		t.Fatal("the publish hook did not fail on publish")
	}

	res := e.pass(t)
	if len(res.HookRetries) != 1 || res.HookRetries[0] != (HookRetry{TaskID: taskID, Reason: "exit 2: gh: auth failed"}) {
		t.Fatalf("first pass retries = %+v, want one failed retry\n%s", res.HookRetries, e.out)
	}
	if n := hookOrderRuns(t, e); n != 2 {
		t.Errorf("after the first pass %d hook runs, want 2 (publish and one retry)", n)
	}
	if _, failed := hookRetryFailure(t, e); !failed {
		t.Error("after a failed retry the publish hook is no longer reported as failed")
	}

	res = e.pass(t)
	if len(res.HookRetries) != 1 || res.HookRetries[0] != (HookRetry{TaskID: taskID, OK: true, PRURL: "https://example.test/pr/7"}) {
		t.Fatalf("second pass retries = %+v, want one successful retry\n%s", res.HookRetries, e.out)
	}
	if n := hookOrderRuns(t, e); n != 3 {
		t.Errorf("after the second pass %d hook runs, want 3", n)
	}
	if reason, failed := hookRetryFailure(t, e); failed {
		t.Errorf("after a successful retry the publish hook is still failed: %s", reason)
	}
	if claims, err := e.o.Store.ClaimedTasks(context.Background()); err != nil || len(claims) != 0 {
		t.Errorf("claims left = %+v, %v", claims, err)
	}

	res = e.pass(t)
	if len(res.HookRetries) != 0 {
		t.Errorf("third pass retries = %+v, want none once the PR opened", res.HookRetries)
	}
	if n := hookOrderRuns(t, e); n != 3 {
		t.Errorf("after the third pass %d hook runs, want still 3", n)
	}
}

func TestHookRetryPassWithoutFailedHookRunsNoHook(t *testing.T) {
	t.Parallel()
	e := hookRetrySetup(t, 0)
	res := e.pass(t)
	if len(res.HookRetries) != 0 {
		t.Errorf("retries = %+v, want none", res.HookRetries)
	}
	if n := hookOrderRuns(t, e); n != 1 {
		t.Errorf("%d hook runs, want only the publish one", n)
	}
}

func TestHookRetrySkipsTaskClaimedElsewhereAsBusy(t *testing.T) {
	t.Parallel()
	e := hookRetrySetup(t, 1)
	ctx := context.Background()
	// A running attempt of the task claims it elsewhere.
	aid, err := e.o.Store.StartAttempt(ctx, taskID, 2, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.SetAttemptProcess(ctx, aid, 4242, "claude", ""); err != nil {
		t.Fatal(err)
	}
	res := e.pass(t)
	if len(res.HookRetries) != 0 {
		t.Errorf("retries = %+v, want none for a busy task", res.HookRetries)
	}
	busy := false
	for _, b := range append(res.Sync.Busy, res.Busy...) {
		busy = busy || b.TaskID == taskID
	}
	if !busy {
		t.Errorf("busy = %+v / %+v, want %s", res.Sync.Busy, res.Busy, taskID)
	}
	if n := hookOrderRuns(t, e); n != 1 {
		t.Errorf("%d hook runs, want only the publish one", n)
	}
}
