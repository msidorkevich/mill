package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// retryDetachedCall is what the fake starter was called with.
type retryDetachedCall struct {
	exe, dir    string
	args        []string
	log, origin string
}

// retryDetachedEnv is an Env with a fixed clock and a starter that records its calls and
// returns pid 4242, or err.
func retryDetachedEnv(calls *[]retryDetachedCall, err error) Env {
	return Env{
		Now: func() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) },
		Starter: func(exe, dir string, args []string, log, origin string) (int, error) {
			*calls = append(*calls, retryDetachedCall{exe, dir, args, log, origin})
			if err != nil {
				return 0, err
			}
			return 4242, nil
		},
	}
}

// retryDetachedRepo is a repository whose goal g1 has a blocked task g1/a.
func retryDetachedRepo(t *testing.T) (string, *store.Store) {
	t.Helper()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	return root, s
}

func TestRetryDetachedWithoutLiveRunStartsOneRun(t *testing.T) {
	t.Parallel()
	root, s := retryDetachedRepo(t)
	var calls []retryDetachedCall
	r := runEnv(t, root, retryDetachedEnv(&calls, nil), "run", "g1", "--retry-blocked")
	if r.code != ExitOK || len(calls) != 1 {
		t.Fatalf("run g1 --retry-blocked: %+v, starter calls %+v, want exit 0 and one call", r, calls)
	}
	c := calls[0]
	paths, err := project.GitRootContext(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(project.PathsAt(paths).Runs, "g1", "run-20260304-050607.log")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	want := retryDetachedCall{exe, paths, []string{"run", "g1", "--retry-blocked", "--foreground"}, logPath, store.OpOriginCLI}
	if !reflect.DeepEqual(c, want) {
		t.Errorf("starter call = %+v, want %+v", c, want)
	}
	line := fmt.Sprintf("Started a detached run of g1 (pid 4242); log: %s. Follow it with mill watch g1 or mill tui.\n", logPath)
	if r.stdout != line {
		t.Errorf("stdout = %q, want %q", r.stdout, line)
	}
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskBlocked {
		t.Errorf("g1/a = %s, want blocked: the caller applies no retry itself", st)
	}
}

func TestRetryDetachedKeepsTheOtherFlags(t *testing.T) {
	t.Parallel()
	root, _ := retryDetachedRepo(t)
	var calls []retryDetachedCall
	r := runEnv(t, root, retryDetachedEnv(&calls, nil), "run", "--retry-blocked", "--no-watch", "--wait-on-limit", "g1")
	want := []string{"run", "g1", "--retry-blocked", "--no-watch=true", "--wait-on-limit=true", "--foreground"}
	if r.code != ExitOK || len(calls) != 1 || !reflect.DeepEqual(calls[0].args, want) {
		t.Fatalf("run with flags: %+v, starter calls %+v, want args %q", r, calls, want)
	}
}

func TestRetryDetachedChildRunsInForeground(t *testing.T) {
	t.Parallel()
	root, s := retryDetachedRepo(t)
	var calls []retryDetachedCall
	env := retryDetachedEnv(&calls, nil)
	env.SchedulerPoll, env.TaskRunPoll = groupBPoll, groupBPoll
	r := runEnv(t, root, env, "run", "g1", "--retry-blocked", "--foreground")
	if r.code != ExitOK || len(calls) != 0 {
		t.Fatalf("child run: %+v, starter calls %+v, want exit 0 and none", r, calls)
	}
	if !strings.Contains(r.stdout, "g1/a: back to pending") {
		t.Errorf("stdout does not show the retry applied in this process:\n%s", r.stdout)
	}
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskVerified {
		t.Errorf("g1/a = %s, want verified", st)
	}
}

func TestRetryDetachedLiveRunTakesTheRequest(t *testing.T) {
	t.Parallel()
	root, s := retryDetachedRepo(t)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	var calls []retryDetachedCall
	r := runEnv(t, root, retryDetachedEnv(&calls, nil), "run", "g1", "--retry-blocked")
	if r.code != ExitOK || !strings.Contains(r.stdout, "retry requested:") || len(calls) != 0 {
		t.Fatalf("retry with a live run: %+v, starter calls %+v, want a request and none", r, calls)
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 1 || reqs[0].GoalID != "g1" {
		t.Errorf("retry requests = %+v, want one for g1", reqs)
	}
}

func TestRetryDetachedStarterErrorSaysToRunInForeground(t *testing.T) {
	t.Parallel()
	root, _ := retryDetachedRepo(t)
	var calls []retryDetachedCall
	r := runEnv(t, root, retryDetachedEnv(&calls, errors.New("no more processes")), "run", "g1", "--retry-blocked")
	if r.code != ExitError || strings.Contains(r.stdout, "Started") {
		t.Fatalf("run with a failing starter: %+v", r)
	}
	for _, want := range []string{"no more processes", "`mill run g1 --retry-blocked`", "run it in the foreground with `mill run g1 --retry-blocked --foreground`"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr = %q, want %q in it", r.stderr, want)
		}
	}
}

func TestRetryDetachedUnknownGoalStartsNothing(t *testing.T) {
	t.Parallel()
	root, _ := retryDetachedRepo(t)
	var calls []retryDetachedCall
	r := runEnv(t, root, retryDetachedEnv(&calls, nil), "run", "g9", "--retry-blocked")
	if r.code != ExitError || len(calls) != 0 || !strings.Contains(r.stderr, "g9") {
		t.Fatalf("retry of an unknown goal: %+v, starter calls %+v, want a refusal and none", r, calls)
	}
}
