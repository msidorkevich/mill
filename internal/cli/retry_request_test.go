package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// retryRequestsOf lists the retry requests not consumed yet.
func retryRequestsOf(t *testing.T, s *store.Store) []store.RetryRequest {
	t.Helper()
	reqs, err := s.RetryRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return reqs
}

func TestRetryBlockedWhileSchedulerRunsIsRequested(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	r := run(t, root, nil, "run", "g1", "--retry-blocked")
	want := fmt.Sprintf("retry requested: the running scheduler (pid %d) puts the blocked and failed tasks of g1 back to pending and runs them; follow it with mill watch", os.Getpid())
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("run g1 --retry-blocked while a g1 scheduler runs: %+v\nwant stdout %s", r, want)
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 1 || reqs[0].GoalID != "g1" {
		t.Fatalf("retry requests = %+v, want one for g1", reqs)
	}
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskBlocked {
		t.Errorf("g1/a = %s, want blocked until the running scheduler applies the request", st)
	}

	// A scheduler of every goal covers a retry of every goal too.
	l.Release()
	all, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	defer all.Release()
	r = run(t, root, nil, "run", "--retry-blocked")
	if r.code != ExitOK || !strings.Contains(r.stdout, "tasks of every goal it runs back to pending") {
		t.Fatalf("run --retry-blocked while a scheduler of every goal runs: %+v", r)
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 2 || reqs[1].GoalID != "" {
		t.Fatalf("retry requests = %+v, want a second one for every goal", reqs)
	}
}

func TestRetryRequestOutsideSchedulerScopeIsRefused(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	pid := os.Getpid()
	cases := []struct {
		scope runlock.Scope
		args  []string
		want  string
	}{
		{runlock.Scope{Goal: "g9"}, []string{"run", "g1", "--retry-blocked"},
			fmt.Sprintf("a scheduler is already running for this repository (pid %d) for goal g9 only; it does not retry goal g1: run `mill run g1 --retry-blocked` after it ends", pid)},
		{runlock.Scope{Goal: "g9"}, []string{"run", "--retry-blocked"},
			fmt.Sprintf("(pid %d) for goal g9 only; it does not retry every goal: run `mill run --retry-blocked` after it ends (or `mill run g9 --retry-blocked` now to retry goal g9)", pid)},
		{runlock.Scope{Task: "adhoc/t"}, []string{"run", "g1", "--retry-blocked"},
			fmt.Sprintf("(pid %d) for task adhoc/t only; it does not retry goal g1: run `mill run g1 --retry-blocked` after it ends", pid)},
	}
	for _, c := range cases {
		l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, c.scope)
		if err != nil {
			t.Fatal(err)
		}
		r := run(t, root, nil, c.args...)
		if err := l.Release(); err != nil {
			t.Fatal(err)
		}
		if r.code != ExitError || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v while a scheduler of %+v runs: %+v\nwant stderr %s", c.args, c.scope, r, c.want)
		}
		if strings.Contains(r.stdout+r.stderr, "picks up") || strings.Contains(r.stdout, "retry requested:") {
			t.Errorf("%v: the refusal claims the running scheduler takes the retry up: %+v", c.args, r)
		}
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 0 {
		t.Errorf("retry requests = %+v, want none", reqs)
	}
}

func TestRetryBlockedWithoutSchedulerUnchanged(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	r := groupBRun(t, root, "run", "g1", "--retry-blocked")
	if r.code != ExitOK {
		t.Fatalf("run g1 --retry-blocked: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1/a: back to pending") || strings.Contains(r.stdout, "retry requested:") {
		t.Errorf("output does not show the retry run in this process:\n%s", r.stdout)
	}
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		if st, _ := statusOf(t, s, id); st != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, st)
		}
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 0 {
		t.Errorf("retry requests = %+v, want none", reqs)
	}
}

func TestRunningSchedulerRetriesRequestedTasks(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `}}`
	root := goalRepo(t, script, "publish = \"auto\"\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := run(t, root, nil, "goal", "add-task", "g2", "--file", addTaskCLIFile(t, "b", `[]`, `["b.txt"]`)); r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	addRemote(t, root)
	s := openTestStore(t, root)
	// b is blocked before the run: the run publishes a and then watches g2 with b blocked.
	storetest.SetStatus(t, s, "g2/b", store.TaskBlocked)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits, requested := 0, ""
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			if st, _ := statusOf(t, s, "g2/b"); st != store.TaskBlocked {
				t.Errorf("g2/b = %s before the request, want blocked", st)
			}
			r := run(t, root, nil, "run", "g2", "--retry-blocked")
			if r.code != ExitOK {
				t.Errorf("run g2 --retry-blocked while the run watches: %+v", r)
				return false
			}
			requested = r.stdout
		}
		if st, _ := statusOf(t, s, "g2/b"); waits > 1 && store.Done(st) {
			cancel()
		}
		if waits > 200 {
			t.Error("the requested retry did not run")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	if !strings.Contains(requested, fmt.Sprintf("retry requested: the running scheduler (pid %d)", os.Getpid())) {
		t.Errorf("the request output does not name the running scheduler:\n%s", requested)
	}
	if st, _ := statusOf(t, s, "g2/b"); st != store.TaskPublished && st != store.TaskVerified {
		t.Fatalf("g2/b = %s, want verified (and published)\n%s\n%s", st, r.stdout, r.stderr)
	}
	watching := strings.Index(r.stdout, "Watching g2 until it lands")
	retried := strings.Index(r.stdout, "Retry requested for goal g2;")
	if watching < 0 || retried < watching {
		t.Errorf("the retry was not taken up while the goal was watched:\n%s", r.stdout)
	}
	for _, want := range []string{"g2/b: back to pending", "g2/b: started"} {
		if !strings.Contains(r.stdout[retried:], want) {
			t.Errorf("output after the request lacks %q:\n%s", want, r.stdout)
		}
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 0 {
		t.Errorf("retry requests = %+v, want none left", reqs)
	}
}

func TestRetryRequestReachesARunTheGoalJoined(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g9", Joined: []string{"g1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()

	r := run(t, root, nil, "run", "g1", "--retry-blocked")
	if r.code != ExitOK || !strings.Contains(r.stdout, "retry requested:") {
		t.Fatalf("run g1 --retry-blocked while a run joined g1: %+v", r)
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 1 || reqs[0].GoalID != "g1" {
		t.Fatalf("retry requests = %+v, want one for g1", reqs)
	}
}
