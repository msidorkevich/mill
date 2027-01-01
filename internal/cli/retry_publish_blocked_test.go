package cli

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// rtpRepo is a repo with a remote whose goal g2 has the publish-blocked task g2/a. Main has
// moved since with its own w.txt, which conflicts with the task's; the resolver writes resolved.
func rtpRepo(t *testing.T, resolved string) (root, bare string, s *store.Store) {
	t.Helper()
	script := `{"tasks": {"g2/a": ` + rebaseResolveSteps(`{"w.txt": "task\n"}`, `{"w.txt": "`+resolved+`"}`) + `}}`
	root = goalRepo(t, script, "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	bare = addRemote(t, root)
	s = openTestStore(t, root)
	rpbBlock(t, s, "g2/a")
	rpbPushMain(t, root, "w.txt", "main\n")
	return root, bare, s
}

// rtpRetry retries g2/a with args: `mill task retry`, which hands it to `mill run g2`
// (taskRetryThenRun), or `mill run --retry-blocked`.
func rtpRetry(t *testing.T, root string, args ...string) result {
	t.Helper()
	if args[0] == "task" {
		return taskRetryThenRun(t, root, args[2])
	}
	return groupBRun(t, root, args...)
}

// rtpAssertPublished checks that task id is published, that its branch contains main and that only its first run used the implementer.
func rtpAssertPublished(t *testing.T, root, bare string, s *store.Store, id string, r result) {
	t.Helper()
	tk := rpbTask(t, s, id)
	if tk.Status != store.TaskPublished || tk.PublishBlocked != 0 {
		t.Fatalf("%s = %s, mark %d: %s\n%s%s", id, tk.Status, tk.PublishBlocked, tk.Reason, r.stdout, r.stderr)
	}
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef(id)]; got == "" || got != br.PublishedSHA {
		t.Errorf("remote review ref %q, published %q", got, br.PublishedSHA)
	}
	gitC(t, root, "merge-base", "--is-ancestor", "main", br.Name) // fails the test when it is not
	if n := rebaseResolveRoles(t, s, id); n["implementer"] != 1 {
		t.Errorf("attempts by role = %v, want no new implementer", n)
	}
	assertNoClaims(t, root)
}

// rtpEach runs test for `mill task retry` and `mill run --retry-blocked` of g2/a, with the exit
// code of a retry that leaves it blocked.
func rtpEach(t *testing.T, test func(t *testing.T, blocked int, args ...string)) {
	t.Run("task retry", func(t *testing.T) {
		t.Parallel()
		test(t, ExitNotVerified, "task", "retry", "g2/a")
	})
	t.Run("run", func(t *testing.T) {
		t.Parallel()
		test(t, ExitNotVerified, "run", "g2", "--retry-blocked")
	})
}

func TestRetryPublishBlockedMovesAndPublishes(t *testing.T) {
	t.Parallel()
	rtpEach(t, func(t *testing.T, _ int, args ...string) {
		root, bare, s := rtpRepo(t, `main\ntask\n`)
		r := rtpRetry(t, root, args...)
		rtpAssertPublished(t, root, bare, s, "g2/a", r)
		if r.code != ExitOK || !strings.Contains(r.stdout, "g2/a is published as ") || strings.Contains(r.stdout, "back to pending") {
			t.Errorf("retry: %+v", r)
		}
		if args[0] == "task" && !strings.Contains(r.stdout, "Retrying g2/a without a new attempt: it is ready; start (or join with) `mill run g2`") {
			t.Errorf("task retry does not say what it did:\n%s", r.stdout)
		}
	})
}

func TestRetryPublishBlockedStaysBlockedWhenTheMoveFails(t *testing.T) {
	t.Parallel()
	rtpEach(t, func(t *testing.T, blocked int, args ...string) {
		// The resolver leaves the conflict markers in place.
		root, bare, s := rtpRepo(t, `<<<<<<< a\nmain\n=======\ntask\n>>>>>>> b\n`)
		r := rtpRetry(t, root, args...)
		tk := rpbTask(t, s, "g2/a")
		if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || !tk.Approved || !strings.Contains(tk.Reason, "moving onto main") {
			t.Errorf("g2/a = %s, approved %v, mark %d: %q", tk.Status, tk.Approved, tk.PublishBlocked, tk.Reason)
		}
		if r.code != blocked || !strings.Contains(r.stdout+r.stderr, tk.Reason) {
			t.Errorf("retry: %+v, want exit code %d and the reason", r, blocked)
		}
		if ref := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef("g2/a")]; ref != "" {
			t.Errorf("published at %s", ref)
		}
		if n := rebaseResolveRoles(t, s, "g2/a"); n["implementer"] != 1 {
			t.Errorf("attempts by role = %v, want no new implementer", n)
		}
	})
}

func TestRetryPublishBlockedRecordsTheBudgetThatStopsTheMove(t *testing.T) {
	t.Parallel()
	root, _, s := rtpRepo(t, `main\ntask\n`)
	// The task budget does not cover the resolver of the move.
	path := project.PathsAt(root).Config
	cfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	limited := strings.Replace(string(cfg), "[budget.task]\nusd = 0.0\n", "[budget.task]\nusd = 0.01\n", 1)
	if err := os.WriteFile(path, []byte(limited), 0o644); err != nil {
		t.Fatal(err)
	}
	r := rtpRetry(t, root, "run", "g2", "--retry-blocked")
	tk := rpbTask(t, s, "g2/a")
	want := store.BlockClear{Kind: store.ClearBudget, Ref: "g2/a"}
	if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || tk.BlockClear == nil || *tk.BlockClear != want {
		t.Errorf("g2/a = %s, mark %d, clear %+v, want publish-blocked with %+v: %s\n%s%s", tk.Status, tk.PublishBlocked, tk.BlockClear, want, tk.Reason, r.stdout, r.stderr)
	}
}

func TestRetryPublishBlockedRecordsAFailureBeforeThePublish(t *testing.T) {
	t.Parallel()
	root, _, s := rpbSolo(t)
	ctx := context.Background()
	paths, cfg, ps, err := openProject(ctx, Env{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	var out, errb strings.Builder
	env := Env{Dir: root, Stdout: &out, Stderr: &errb}
	rv, err := newMoveResolver(env, "run", paths, cfg, ps, env.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host.Kind = "no-such-host"
	err = republishBlocked(ctx, env, ps, cfg, paths, store.NewClaimer("run"), rv, rpbTask(t, s, "solo"))
	if err == nil || !strings.Contains(err.Error(), "solo cannot be published") {
		t.Errorf("error = %v", err)
	}
	if tk := rpbTask(t, s, "solo"); tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || !tk.Approved || !strings.Contains(tk.Reason, "cannot be published") {
		t.Errorf("solo = %s, approved %v, mark %d: %q", tk.Status, tk.Approved, tk.PublishBlocked, tk.Reason)
	}
}

func TestRetryPublishBlockedRequestIsServedByTheRunningRun(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `}}`
	root := goalRepo(t, script, "")
	for _, args := range [][]string{
		{"plan", "--file", writePlan(t, rwPlan)},
		{"plan", "approve", "g2"},
		{"goal", "add-task", "g2", "--file", addTaskCLIFile(t, "b", `[]`, `["b.txt"]`)},
		{"run", "g2"},
	} {
		if r := groupBRun(t, root, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	bare := addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK {
		t.Fatalf("review approve: %+v", r)
	}
	s := openTestStore(t, root)
	rpbBlock(t, s, "g2/b")

	// The run watches the published g2/a when the retry is requested.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			r := run(t, root, nil, "run", "g2", "--retry-blocked")
			if r.code != ExitOK || !strings.Contains(r.stdout, "retry requested: ") {
				t.Errorf("run g2 --retry-blocked while the run watches: %+v", r)
				return false
			}
		}
		if waits > 1 && rpbTask(t, s, "g2/b").Status == store.TaskPublished {
			cancel()
		}
		if hung() {
			t.Error("the requested retry did not run")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	rtpAssertPublished(t, root, bare, s, "g2/b", r)
	if strings.Contains(r.stdout, "g2/b: started") || strings.Contains(r.stdout, "g2/b: back to pending") {
		t.Errorf("g2/b was run again:\n%s", r.stdout)
	}
}
