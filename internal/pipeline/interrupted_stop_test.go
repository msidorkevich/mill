package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// stopRunner plays inner and, once the verifier's run has finished and before the pipeline
// reads its result, calls after with the request.
type stopRunner struct {
	inner runner.Runner
	after func(req runner.Request)
	done  bool
}

func (r *stopRunner) Name() string { return "fake" }
func (r *stopRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	res, err := r.inner.Run(ctx, req)
	if req.Role == runner.RoleVerifier && !r.done {
		r.done = true
		r.after(req)
	}
	return res, err
}

func stopSetup(t *testing.T) *env {
	t.Helper()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "t")
	return e
}

// failedStatusEvents counts the task-status events of id that mark it failed.
func (e *env) failedStatusEvents(t *testing.T, id string) int {
	t.Helper()
	n := 0
	for _, ev := range e.events(t, id, "task-status") {
		if ev["status"] == store.TaskFailed {
			n++
		}
	}
	return n
}

func TestRunStoppedWhileVerifierFinishesIsInterrupted(t *testing.T) {
	t.Parallel()
	e := stopSetup(t)
	finished, release := make(chan string, 1), make(chan struct{})
	e.p.Runner = &stopRunner{inner: e.fake, after: func(req runner.Request) {
		finished <- req.Dir
		<-release
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		out Outcome
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := e.p.Run(ctx, "t")
		done <- result{out, err}
	}()
	wt := testenv.Receive(t, "the verifier run to finish", finished)
	// The run is stopped as the verifier finishes, and the git reads after it fail: the
	// worktree has no HEAD to read.
	cancel()
	gitFile, moved := filepath.Join(wt, ".git"), filepath.Join(t.TempDir(), "git")
	if err := os.Rename(gitFile, moved); err != nil {
		t.Fatal(err)
	}
	close(release)
	r := testenv.Receive(t, "the return of the stopped run", done)
	if err := os.Rename(moved, gitFile); err != nil {
		t.Fatal(err)
	}
	if r.err != nil || r.out.Status != store.TaskBlocked || r.out.Reason != "interrupted" {
		t.Fatalf("outcome = %+v, %v; want blocked, interrupted\n%s", r.out, r.err, e.out)
	}
	if !strings.Contains(e.out.String(), "t: interrupted: ") {
		t.Fatalf("the run did not stop on the failed read after the verifier\n%s", e.out)
	}
	tk := e.storedTask(t, "t")
	if tk.Status != store.TaskBlocked || tk.Reason != "interrupted" || tk.Phase != store.PhaseVerify {
		t.Fatalf("task = %s/%q/%q, want blocked/interrupted/%s\n%s", tk.Status, tk.Reason, tk.Phase, store.PhaseVerify, e.out)
	}
	if n := e.failedStatusEvents(t, "t"); n != 0 {
		t.Fatalf("%d task-status event(s) to failed, want none\n%s", n, e.out)
	}

	// The next run resumes at the verifier with its whole max_attempts of 1 left: the stopped
	// run used none of it.
	if out := e.run(t, "t"); out.Status != store.TaskVerified {
		t.Fatalf("next run = %+v, want verified\n%s", out, e.out)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 1 {
		t.Fatalf("implementer ran %d times, want once\n%s", n, e.out)
	}
	if n := e.failedStatusEvents(t, "t"); n != 0 {
		t.Fatalf("%d task-status event(s) to failed, want none\n%s", n, e.out)
	}
}

func TestRunHostFailureAfterVerifierHoldsForTheHost(t *testing.T) {
	t.Parallel()
	e := stopSetup(t)
	// The git reads after the verifier fail with a host failure's text: the worktree's path,
	// which every git version names when the worktree has no .git, carries it.
	e.p.Cfg.WorktreeRoot = filepath.Join(t.TempDir(), "No user exists for uid 501")
	e.p.Runner = &stopRunner{inner: e.fake, after: func(req runner.Request) {
		if err := os.Remove(filepath.Join(req.Dir, ".git")); err != nil {
			t.Error(err)
		}
	}}
	out, err := e.p.Run(context.Background(), "t")
	if err != nil || out.Status != store.TaskBlocked || !out.HostFailed || !strings.HasPrefix(out.Reason, "host: ") || !strings.Contains(e.out.String(), "No user exists for uid 501") {
		t.Fatalf("outcome = %+v, %v; want a host hold\n%s", out, err, e.out)
	}
	tk := e.storedTask(t, "t")
	if tk.Status != store.TaskBlocked || tk.Reason != out.Reason || tk.Phase != store.PhaseVerify {
		t.Fatalf("task = %s/%q/%q, want blocked/%q/%s\n%s", tk.Status, tk.Reason, tk.Phase, out.Reason, store.PhaseVerify, e.out)
	}
	if n := e.failedStatusEvents(t, "t"); n != 0 {
		t.Fatalf("%d task-status event(s) to failed, want none\n%s", n, e.out)
	}
}

func TestRunOtherErrorAfterVerifierFailsTheTask(t *testing.T) {
	t.Parallel()
	e := stopSetup(t)
	// The git reads after the verifier fail: the worktree has no HEAD to read.
	e.p.Runner = &stopRunner{inner: e.fake, after: func(req runner.Request) {
		if err := os.Remove(filepath.Join(req.Dir, ".git")); err != nil {
			t.Error(err)
		}
	}}
	out, err := e.p.Run(context.Background(), "t")
	if err == nil || out.Status != store.TaskFailed || !strings.HasPrefix(out.Reason, "mill error: ") {
		t.Fatalf("outcome = %+v, %v; want failed with a mill error\n%s", out, err, e.out)
	}
	if tk := e.storedTask(t, "t"); tk.Status != store.TaskFailed {
		t.Fatalf("task = %s/%q, want failed\n%s", tk.Status, tk.Reason, e.out)
	}
}

func (e *env) storedTask(t *testing.T, id string) store.Task {
	t.Helper()
	tk, err := e.p.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}
