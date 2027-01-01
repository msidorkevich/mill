package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// dirtyStopRunner plays its first implementer call as an agent that writes partial.txt into
// the worktree, calls stop and then waits until its run is cancelled. Later implementer calls
// only wait too when hang is set; every other call goes to fake.
type dirtyStopRunner struct {
	fake   *runner.Fake
	stop   func()
	before func() // when set, runs after partial.txt is written and before stop
	hang   bool
	done   bool
}

func (r *dirtyStopRunner) Name() string { return r.fake.Name() }

func (r *dirtyStopRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role != runner.RoleImplementer || r.done && !r.hang {
		return r.fake.Run(ctx, req)
	}
	if r.done {
		<-ctx.Done()
		return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}, nil
	}
	r.done = true
	if err := os.WriteFile(filepath.Join(req.Dir, "partial.txt"), []byte("wip\n"), 0o644); err != nil {
		return runner.Result{}, err
	}
	if r.before != nil {
		r.before()
	}
	r.stop()
	<-ctx.Done()
	return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}, nil
}

// assertSavedAndReset checks that the task's worktree is clean at its recorded head, that a
// worktree-saved event names a patch under runs/<id>/a1/ holding partial.txt.
func (e *env) assertSavedAndReset(t *testing.T, id string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if head != br.HeadSHA {
		t.Fatalf("worktree HEAD = %s, recorded head = %s", head, br.HeadSHA)
	}
	if st, err := gitx.Run(ctx, br.Worktree, "status", "--porcelain"); err != nil || strings.TrimSpace(st) != "" {
		t.Fatalf("worktree not clean (%v):\n%s", err, st)
	}
	evs := e.events(t, id, "worktree-saved")
	if len(evs) != 1 {
		t.Fatalf("worktree-saved events = %v, want 1\n%s", evs, e.out)
	}
	if evs[0]["head"] != br.HeadSHA {
		t.Fatalf("worktree-saved head = %v, want %s", evs[0]["head"], br.HeadSHA)
	}
	patch, _ := evs[0]["patch"].(string)
	if filepath.Dir(patch) != filepath.Join(e.p.Paths.Runs, id, "a1") {
		t.Fatalf("patch %q is not under runs/%s/a1", patch, id)
	}
	data, err := os.ReadFile(patch)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "partial.txt") || !strings.Contains(string(data), "+wip") {
		t.Fatalf("patch does not hold partial.txt:\n%s", data)
	}
	if !strings.Contains(e.out.String(), "saved uncommitted changes to "+patch+" (1 file(s)); worktree reset to ") {
		t.Fatalf("no save line in the log:\n%s", e.out)
	}
}

func TestStoppedAttemptSavesUncommittedWorkAndResets(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		reason string
	}{
		{"timeout", "timed out"},
		{"interrupt", "interrupted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", runner.Script{
				runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
				runner.RoleVerifier:    {verdict("pass")},
			}, func(c *config.Config) {
				c.MaxAttempts = 1
				c.Runner.AttemptTimeout = config.Duration{Duration: testenv.HangLimit(t)}
			})
			e.task(t, "t1")
			ctx, cancel := context.WithCancel(testenv.HangContext(t))
			defer cancel()
			stop := cancel
			if tc.name == "timeout" {
				// The attempt and its retry time out however late the short timeout is noticed.
				e.p.Cfg.Runner.AttemptTimeout = config.Duration{Duration: 20 * time.Millisecond}
				stop = func() {}
			}
			e.p.Runner = &dirtyStopRunner{fake: e.fake, stop: stop, hang: tc.name == "timeout"}
			out, err := e.p.Run(ctx, "t1")
			if err != nil {
				t.Fatalf("Run: %v\n%s", err, e.out)
			}
			if out.Status != store.TaskBlocked {
				t.Fatalf("outcome = %+v, want blocked\n%s", out, e.out)
			}
			task := e.storedTask(t, "t1")
			if task.Status != store.TaskBlocked || !strings.Contains(task.Reason, tc.reason) {
				t.Fatalf("task = %s %q, want blocked with %q", task.Status, task.Reason, tc.reason)
			}
			e.assertSavedAndReset(t, "t1")
		})
	}
}

func TestPrepareAbortsHalfwayMergeAndGoesOn(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a": "1\n"})},
		runner.RoleVerifier:    {verdict("fail", "nope")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t1")
	e.run(t, "t1")
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// main adds a conflicting a; merging it into the task worktree stops halfway.
	if _, err := gitx.Run(ctx, e.root, "checkout", "-q", "-b", "side"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.root, "a"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, e.root, "conflicting a"); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Run(ctx, br.Worktree, "-c", "user.name=t", "-c", "user.email=t@localhost", "merge", "side"); err == nil {
		t.Fatal("merge of side did not conflict")
	}
	if ok, err := gitx.GitPathExists(ctx, br.Worktree, "MERGE_HEAD"); err != nil || !ok {
		t.Fatalf("no MERGE_HEAD after the conflicting merge (%v)", err)
	}
	if err := e.p.Store.SetTaskStatus(ctx, "t1", store.TaskPending, "", ""); err != nil {
		t.Fatal(err)
	}
	e.fake = runner.NewFake(runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"b": "2\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	})
	e.p.Runner = e.fake
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	evs := e.events(t, "t1", "worktree-saved")
	if len(evs) != 1 || evs[0]["aborted"] != "merge" || evs[0]["reason"] != "prepare found uncommitted changes" {
		t.Fatalf("worktree-saved events = %v, want one aborting the merge\n%s", evs, e.out)
	}
	if ok, err := gitx.GitPathExists(ctx, br.Worktree, "MERGE_HEAD"); err != nil || ok {
		t.Fatalf("MERGE_HEAD left after prepare (%v)", err)
	}
	if parents, _ := gitx.Run(ctx, br.Worktree, "log", "--merges", "--format=%H", "HEAD"); strings.TrimSpace(parents) != "" {
		t.Fatalf("the halfway merge was committed:\n%s", parents)
	}
}

func TestPrepareAbortsHalfwayRebaseAndGoesOn(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a": "1\n"})},
		runner.RoleVerifier:    {verdict("fail", "nope")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t1")
	e.run(t, "t1")
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	// side adds a conflicting a; rebasing the task branch onto it stops halfway, HEAD detached.
	if _, err := gitx.Run(ctx, e.root, "checkout", "-q", "-b", "side"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.root, "a"), []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	side, err := gitx.CommitAll(ctx, e.root, "conflicting a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Run(ctx, br.Worktree, "-c", "user.name=t", "-c", "user.email=t@localhost", "rebase", "side"); err == nil {
		t.Fatal("rebase onto side did not conflict")
	}
	if ok, err := gitx.RebaseInProgress(ctx, br.Worktree); err != nil || !ok {
		t.Fatalf("no rebase in progress after the conflicting rebase (%v)", err)
	}
	if err := e.p.Store.SetTaskStatus(ctx, "t1", store.TaskPending, "", ""); err != nil {
		t.Fatal(err)
	}
	e.fake = runner.NewFake(runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"b": "2\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	})
	e.p.Runner = e.fake
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	evs := e.events(t, "t1", "worktree-saved")
	if len(evs) != 1 || evs[0]["aborted"] != "rebase" || evs[0]["head"] != br.HeadSHA {
		t.Fatalf("worktree-saved events = %v, want one aborting the rebase at %s\n%s", evs, br.HeadSHA, e.out)
	}
	if ok, err := gitx.RebaseInProgress(ctx, br.Worktree); err != nil || ok {
		t.Fatalf("rebase left in progress after prepare (%v)", err)
	}
	if !gitx.IsWorktreeOn(ctx, br.Worktree, BranchName("t1")) {
		t.Fatalf("worktree %s is not on %s after prepare", br.Worktree, BranchName("t1"))
	}
	if _, err := gitx.Run(ctx, br.Worktree, "merge-base", "--is-ancestor", br.HeadSHA, "HEAD"); err != nil {
		t.Fatalf("the branch's recorded head %s is not in its history: %v", br.HeadSHA, err)
	}
	if _, err := gitx.Run(ctx, br.Worktree, "merge-base", "--is-ancestor", side, "HEAD"); err == nil {
		t.Fatalf("the branch was reset onto the commit the rebase stopped at")
	}
}

// breakRuns replaces runs/<id> with a regular file, so no patch can be written under it.
func (e *env) breakRuns(t *testing.T, id string) {
	t.Helper()
	dir := filepath.Join(e.p.Paths.Runs, id)
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "runs-"+id)); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSaveFailureIsReturnedNamingTheWorktree(t *testing.T) {
	t.Parallel()
	t.Run("stopped attempt", func(t *testing.T) {
		t.Parallel()
		// The attempt times out: the run itself is not stopped, so its error is returned rather
		// than blocking the task as interrupted.
		e := setup(t, "true", runner.Script{}, func(c *config.Config) {
			c.MaxAttempts = 1
			c.Runner.AttemptTimeout = config.Duration{Duration: 20 * time.Millisecond}
		})
		e.task(t, "t1")
		e.p.Runner = &dirtyStopRunner{fake: e.fake, stop: func() {}, before: func() { e.breakRuns(t, "t1") }}
		_, err := e.p.Run(testenv.HangContext(t), "t1")
		br, gerr := e.p.Store.GetBranch(context.Background(), "t1")
		if gerr != nil {
			t.Fatal(gerr)
		}
		if err == nil || !strings.Contains(err.Error(), br.Worktree) {
			t.Fatalf("Run error = %v, want one naming worktree %s\n%s", err, br.Worktree, e.out)
		}
		if _, statErr := os.Stat(filepath.Join(br.Worktree, "partial.txt")); statErr != nil {
			t.Fatalf("partial.txt was removed although it was not saved: %v", statErr)
		}
	})
	t.Run("prepare", func(t *testing.T) {
		t.Parallel()
		e := setup(t, "true", runner.Script{
			runner.RoleImplementer: {impl(map[string]string{"a": "1\n"})},
			runner.RoleVerifier:    {verdict("fail", "nope")},
		}, func(c *config.Config) { c.MaxAttempts = 1 })
		e.task(t, "t1")
		e.run(t, "t1")
		ctx := context.Background()
		br, err := e.p.Store.GetBranch(ctx, "t1")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(br.Worktree, "partial.txt"), []byte("wip\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		e.breakRuns(t, "t1")
		if err := e.p.Store.SetTaskStatus(ctx, "t1", store.TaskPending, "", ""); err != nil {
			t.Fatal(err)
		}
		_, err = e.p.Run(ctx, "t1")
		if err == nil || !strings.Contains(err.Error(), br.Worktree) {
			t.Fatalf("Run error = %v, want one naming worktree %s\n%s", err, br.Worktree, e.out)
		}
		if _, statErr := os.Stat(filepath.Join(br.Worktree, "partial.txt")); statErr != nil {
			t.Fatalf("partial.txt was removed although it was not saved: %v", statErr)
		}
	})
}
