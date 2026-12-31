package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// trgAt is the fixed queue time of the gate commands of these tests.
var trgAt = time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)

// trgTask is the task file `mill task run` runs in these tests.
const trgTask = `{"id": "solo", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
  "checks": ["test -f a.txt"], "owns": [], "depends_on": [], "size": "S"}`

// trgRepo is a flaky-retry repo whose check_cmd passes.
func trgRepo(t *testing.T) flakyRetryRepo {
	t.Helper()
	e := newFlakyRetryRepo(t)
	if err := os.WriteFile(filepath.Join(e.gateDir, "marker"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.script(t, flakyRetryFiles("one\n"), flakyRetryPass, "")
	return e
}

// trgQueue queues a gate command of root's HEAD that runs cmd.
func trgQueue(t *testing.T, s *store.Store, root, cmd string) int64 {
	t.Helper()
	id, err := trgTryQueue(s, root, cmd)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// trgTryQueue is trgQueue for a goroutine other than the test's.
func trgTryQueue(s *store.Store, root, cmd string) (int64, error) {
	ctx := context.Background()
	head, err := gitx.Run(ctx, root, "rev-parse", "HEAD")
	if err != nil {
		return 0, err
	}
	return gatecmd.Queue(ctx, s, gatecmd.Input{
		Commit: strings.TrimSpace(head), Cmds: []string{cmd}, Fingerprint: "trg", Root: root,
	}, 0, "test", trgAt)
}

// trgRunAsync runs `mill task run` of trgTask in root on a goroutine. The End closes when it
// has returned; its result is then on the channel.
func trgRunAsync(t *testing.T, root string) (<-chan result, testenv.End) {
	t.Helper()
	file := writeFile(t, trgTask)
	res := make(chan result, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res <- groupBRun(t, root, "task", "run", "--file", file)
	}()
	return res, testenv.End{What: "mill task run returned", C: done}
}

// trgHook replaces the run's runner: each agent request first calls before with the request's
// context, then runs.
func trgHook(t *testing.T, before func(ctx context.Context) error) {
	t.Helper()
	orig := newRunnersFn
	newRunnersFn = func(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
		r, allow, err := orig(cfg, paths, h)
		if err != nil {
			return nil, nil, err
		}
		return trgRunner{inner: r, before: before}, allow, nil
	}
	t.Cleanup(func() { newRunnersFn = orig })
}

type trgRunner struct {
	inner  runner.Runner
	before func(ctx context.Context) error
}

func (r trgRunner) Name() string { return r.inner.Name() }
func (r trgRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if err := r.before(ctx); err != nil {
		return runner.Result{}, err
	}
	return r.inner.Run(ctx, req)
}

func TestTaskRunExecutesGateCommands(t *testing.T) {
	e := trgRepo(t)
	marker := filepath.Join(e.gateDir, "trg-ran")
	// At the first agent request the hook queues a gate command and holds the agent until the
	// test has seen the command end, so only an executor of `mill task run` can let it go on.
	queued := make(chan int64, 1)
	release := make(chan struct{})
	var once sync.Once
	trgHook(t, func(ctx context.Context) error {
		var err error
		once.Do(func() {
			var id int64
			if id, err = trgTryQueue(e.s, e.root, "touch "+testenv.Quote(marker)); err != nil {
				t.Errorf("queue a gate command: %v", err)
				return
			}
			queued <- id
			select {
			case <-release:
			case <-ctx.Done():
			}
		})
		return err
	})
	res, end := trgRunAsync(t, e.root)
	id := testenv.ReceiveUntil(t, "the gate command queued by the agent", queued, end)
	var c store.Command
	testenv.EventuallyUntil(t, "the gate command queued during mill task run to end", func() bool {
		var err error
		if c, err = e.s.CommandByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return c.State == store.CommandDone || c.State == store.CommandFailed
	}, end)
	close(release)
	r := testenv.Receive(t, "the result of mill task run", res)
	if r.code != ExitOK {
		t.Fatalf("task run: %+v", r)
	}
	if c.State != store.CommandDone {
		t.Fatalf("gate command %d ended %q, want %q: %s\n%s", id, c.State, store.CommandDone, c.Outcome, r.stderr)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the queued gate command did not run: %v", err)
	}
}

func TestTaskRunReportsGateExecutorFailure(t *testing.T) {
	e := trgRepo(t)
	// A command row the store cannot read makes every read of the command queue fail, so the
	// executor fails on its first poll.
	bad := trgQueue(t, e.s, e.root, "true")
	if _, err := e.s.DB().ExecContext(context.Background(), `UPDATE commands SET queued_at = ? WHERE id = ?`, "not a time", bad); err != nil {
		t.Fatal(err)
	}
	// The agent waits until the attempt is cancelled: only the failed executor ends it.
	trgHook(t, func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	res, _ := trgRunAsync(t, e.root)
	r := testenv.Receive(t, "the result of mill task run", res)
	if r.code != ExitError {
		t.Fatalf("task run exited %d, want %d: %+v", r.code, ExitError, r)
	}
	if !strings.Contains(r.stderr, "the gate executor failed") {
		t.Fatalf("stderr does not report the executor failure:\n%s", r.stderr)
	}

	// The executor has stopped: a command queued now is not claimed, and none is held.
	ctx := context.Background()
	if _, err := e.s.DB().ExecContext(ctx, `DELETE FROM commands WHERE id = ?`, bad); err != nil {
		t.Fatal(err)
	}
	id := trgQueue(t, e.s, e.root, "true")
	cs, err := e.s.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].ID != id || cs[0].State != store.CommandQueued || cs[0].Holder != "" {
		t.Fatalf("commands after mill task run = %+v, want only %d queued and unclaimed", cs, id)
	}
	claims, err := e.s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for task, cl := range claims {
		if strings.Contains(cl.Command, "task run") {
			t.Errorf("task %s is still claimed by %+v after mill task run returned", task, cl)
		}
	}
}
