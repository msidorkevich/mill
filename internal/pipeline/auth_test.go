package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// authWorkRunner writes work.txt into the worktree on every implementer call, as an agent
// does before its login fails, then plays the fake runner.
type authWorkRunner struct{ fake *runner.Fake }

func (r authWorkRunner) Name() string { return r.fake.Name() }

func (r authWorkRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer {
		if err := os.WriteFile(filepath.Join(req.Dir, "work.txt"), []byte("work\n"), 0o644); err != nil {
			return runner.Result{}, err
		}
	}
	return r.fake.Run(ctx, req)
}

// pausingSlot records PauseAgents calls; once paused, Acquire returns ErrAgentsPaused.
type pausingSlot struct{ paused bool }

func (s *pausingSlot) Acquire(context.Context) error {
	if s.paused {
		return ErrAgentsPaused
	}
	return nil
}
func (s *pausingSlot) Release()     {}
func (s *pausingSlot) PauseAgents() { s.paused = true }

func TestAuthExpiredImplementerCommitsWorkAndReturnsTaskToPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {{AuthError: "Failed to authenticate. API Error: 401"}},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.p.Runner = authWorkRunner{e.fake}
	e.task(t, "t1")
	slot := &pausingSlot{}
	out, err := e.p.Run(WithAgentSlot(ctx, slot), "t1")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, e.out)
	}
	if out.Status != store.TaskPending || !out.AuthExpired || out.AuthRunner != "fake" || out.Reason != AuthReason("fake") {
		t.Fatalf("outcome = %+v", out)
	}
	if !slot.paused {
		t.Error("the agent slot was not told to pause the run's agents")
	}
	tk, err := e.p.Store.GetTask(ctx, "t1")
	if err != nil || tk.Status != store.TaskPending {
		t.Fatalf("task = %+v, %v; want pending", tk, err)
	}
	as, err := e.p.Store.Attempts(ctx, "t1")
	if err != nil || len(as) != 1 || as[0].Status != "auth" {
		t.Fatalf("attempts = %+v, %v; want one finished with status auth", as, err)
	}
	br, err := e.p.Store.GetBranch(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := gitx.Run(ctx, br.Worktree, "show", br.HeadSHA+":work.txt"); err != nil || strings.TrimSpace(got) != "work" {
		t.Fatalf("work.txt at the branch head = %q, %v; want the agent's work committed", got, err)
	}
	if changed, err := gitx.HasChanges(ctx, br.Worktree); err != nil || changed {
		t.Fatalf("worktree has uncommitted changes (%v, %v)", changed, err)
	}

	// The next run has the full max_attempts: it fails once and passes on its second attempt.
	e.p.Runner = runner.NewFake(runner.Script{
		runner.RoleImplementer: {{Error: "gave up"}, impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	})
	out = e.run(t, "t1")
	if out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
}

func TestAuthExpiredVerifierReturnsTaskToPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {{AuthError: "authentication_error"}},
	}, nil)
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskPending || !out.AuthExpired || out.AuthRunner != "fake" {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if tk, err := e.p.Store.GetTask(ctx, "t1"); err != nil || tk.Status != store.TaskPending {
		t.Fatalf("task = %+v, %v; want pending", tk, err)
	}
}

func TestAuthPausedRunReturnsWaitingTaskToPendingWithoutAnAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "test -f hello.txt", runner.Script{}, nil)
	e.task(t, "t1")
	out, err := e.p.Run(WithAgentSlot(ctx, &pausingSlot{paused: true}), "t1")
	if err != nil {
		t.Fatalf("Run: %v\n%s", err, e.out)
	}
	if out.Status != store.TaskPending || out.AuthExpired || out.Attempts != 0 {
		t.Fatalf("outcome = %+v; want pending, not reporting its own expired login, no attempt", out)
	}
	if as, err := e.p.Store.Attempts(ctx, "t1"); err != nil || len(as) != 0 {
		t.Fatalf("attempts = %+v, %v; want none", as, err)
	}
	if len(e.fake.Calls()) != 0 {
		t.Fatalf("an agent ran: %+v", e.fake.Calls())
	}
}
