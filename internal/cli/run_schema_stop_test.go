package cli

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runSchemaStopRunner wraps the run's runner: the implementer of g1/s signals started and then
// holds until the run's context ends, so the run stays up until something stops it.
type runSchemaStopRunner struct {
	inner   runner.Runner
	started func()
}

func (r runSchemaStopRunner) Name() string { return r.inner.Name() }
func (r runSchemaStopRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
		r.started()
		<-ctx.Done()
		return runner.Result{}, context.Cause(ctx)
	}
	return r.inner.Run(ctx, req)
}

// runSchemaStopHook makes the run's runner a runSchemaStopRunner. Not parallel: it replaces
// newRunnersFn.
func runSchemaStopHook(t *testing.T, started func()) {
	t.Helper()
	orig := newRunnersFn
	newRunnersFn = func(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
		r, allow, err := orig(cfg, paths, h)
		if err != nil {
			return nil, nil, err
		}
		return runSchemaStopRunner{inner: r, started: started}, allow, nil
	}
	t.Cleanup(func() { newRunnersFn = orig })
}

func TestRunStopsWhenDatabaseMigratedByNewerMill(t *testing.T) {
	root, _ := liveConfigRepo(t, "S", 1, "8.0")
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	started := make(chan struct{})
	var once sync.Once
	runSchemaStopHook(t, func() { once.Do(func() { close(started) }) })
	tick := make(chan struct{})
	env := Env{
		Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: time.Millisecond,
		StaleWait: func(ctx context.Context, d time.Duration) bool {
			select {
			case <-tick:
				return true
			case <-ctx.Done():
				return false
			}
		},
	}
	done := make(chan int, 1)
	exited := make(chan struct{})
	end := testenv.End{What: "mill run returned", C: exited}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		defer close(exited)
		done <- Run(ctx, env, []string{"run", "g1"})
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
		if t.Failed() {
			t.Logf("mill run stdout:\n%s\nmill run stderr:\n%s", stdout.String(), stderr.String())
		}
	})
	testenv.ReceiveUntil(t, "the first agent to start", started, end)

	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SimulateNewerSchema(context.Background(), s, store.LatestVersion+1, store.LatestVersion+1); err != nil {
		t.Fatal(errors.Join(err, s.Close()))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	testenv.SendUntil(t, "the stale check to wait", tick, struct{}{}, end)
	code := testenv.ReceiveUntil(t, "the run to end", done, end)
	if code != ExitSchemaNewer || ExitSchemaNewer != 5 {
		t.Fatalf("mill run exit = %d, want 5", code)
	}
	out := stdout.String()
	for _, want := range []string{"the mill database was migrated by a newer mill", "restart onto the new binary"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout lacks %q:\n%s", want, out)
		}
	}
	if n := strings.Count(out, "mill run: the mill database was migrated by a newer mill"); n != 1 {
		t.Errorf("restart line printed %d times, want once:\n%s", n, out)
	}
}
