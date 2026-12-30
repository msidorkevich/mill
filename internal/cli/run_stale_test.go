package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runStaleRun is a `mill run g1` kept alive by a barrier in the agent of g1/s, whose stale
// checks run once per send on tick.
type runStaleRun struct {
	root, worktrees, exe string
	stdout, stderr       *syncBuffer
	tick                 chan struct{}
	release              chan struct{}
	done                 chan int
	exited               chan struct{} // closed after the exit code is sent to done
	finished             sync.Once
}

// end is the end of every wait on the run: the run returned, so nothing it was to do happens.
func (r *runStaleRun) end() testenv.End {
	return testenv.End{What: "mill run returned", C: r.exited}
}

// finish lets the blocked agent go on and waits for the run to end.
func (r *runStaleRun) finish(t *testing.T) {
	t.Helper()
	r.finished.Do(func() {
		close(r.release)
		testenv.Receive(t, "the run to end", r.done)
	})
}

// runStaleStart starts the run and returns once its first agent is blocked at the barrier.
// Not parallel: it replaces newRunnersFn.
func runStaleStart(t *testing.T) *runStaleRun {
	t.Helper()
	root, worktrees := liveConfigRepo(t, "S", 1, "8.0")
	exe := filepath.Join(t.TempDir(), "mill")
	if err := os.WriteFile(exe, []byte("mill binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &runStaleRun{root: root, worktrees: worktrees, exe: exe, stdout: &syncBuffer{}, stderr: &syncBuffer{},
		tick: make(chan struct{}), release: make(chan struct{}), done: make(chan int, 1), exited: make(chan struct{})}
	started := make(chan struct{})
	var once sync.Once
	liveConfigHook(t, func(req runner.Request) {
		if req.TaskID == "g1/s" && req.Role == runner.RoleImplementer {
			once.Do(func() { close(started) })
			<-r.release
		}
	})
	env := Env{
		Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: time.Millisecond,
		Executable: func() (string, error) { return exe, nil },
		StaleWait: func(ctx context.Context, d time.Duration) bool {
			select {
			case <-r.tick:
				return true
			case <-ctx.Done():
				return false
			}
		},
	}
	go func() {
		r.done <- Run(context.Background(), env, []string{"run", "g1"})
		close(r.exited)
	}()
	t.Cleanup(func() { r.finish(t) })
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("mill run stdout:\n%s\nmill run stderr:\n%s", r.stdout.String(), r.stderr.String())
		}
	})
	testenv.ReceiveUntil(t, "the first agent to start", started, r.end())
	return r
}

// check ends one wait of the stale check, which then checks once. The send returns when the
// check goroutine is in its wait, so a second check proves the check before it finished.
func (r *runStaleRun) check(t *testing.T) {
	t.Helper()
	// The run's output is logged by the cleanup of runStaleStart when this fails.
	testenv.SendUntil(t, "the stale check to wait", r.tick, struct{}{}, r.end())
}

func (r *runStaleRun) lockStale(t *testing.T) string {
	t.Helper()
	_, sc, held, err := runlock.Holder(project.PathsAt(r.root).RunLock)
	if err != nil || !held {
		t.Fatalf("run lock: held=%v err=%v", held, err)
	}
	return sc.Stale
}

func TestRunStaleBinaryChangePrintsOnceAndMarksTheLock(t *testing.T) {
	r := runStaleStart(t)
	r.check(t)
	r.check(t) // the first check finished before the binary changes
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(r.exe, later, later); err != nil {
		t.Fatal(err)
	}
	// The check the second send started may still run after the change, find it and stop
	// waiting, so tick only while the check still waits.
	testenv.EventuallyUntil(t, "the lock to be marked stale", func() bool {
		if r.lockStale(t) != "" {
			return true
		}
		select {
		case r.tick <- struct{}{}:
		default:
		}
		return false
	}, r.end())
	if st := r.lockStale(t); !strings.Contains(st, r.exe) {
		t.Fatalf("stale reason %q does not name %s", st, r.exe)
	}
	r.finish(t)
	want := "mill run: this run uses an older mill binary than " + r.exe + " ("
	if n := strings.Count(r.stdout.String(), want); n != 1 {
		t.Fatalf("%d stale lines, want 1\n%s\n%s", n, r.stdout.String(), r.stderr.String())
	}
}

func TestRunStaleUnknownConfigKeyPrintsOnceAndMarksTheLock(t *testing.T) {
	r := runStaleStart(t)
	liveConfigWrite(t, r.root, "no_such_key = 1\n"+liveConfigToml(r.worktrees, 1, "8.0"))
	r.check(t)
	testenv.EventuallyUntil(t, "the lock to be marked stale", func() bool { return r.lockStale(t) != "" }, r.end())
	if st := r.lockStale(t); !strings.Contains(st, "no_such_key") {
		t.Fatalf("stale reason %q does not name the key", st)
	}
	out := r.stdout.String()
	want := "mill run: .mill/config.toml has keys this mill does not know (no_such_key)"
	if n := strings.Count(out, want); n != 1 {
		t.Fatalf("%d config stale lines, want 1\n%s", n, out)
	}
	if strings.Contains(out, "older mill binary") {
		t.Fatalf("the binary was reported as replaced\n%s", out)
	}
}

func TestRunStaleInvalidConfigValueOnlyWarns(t *testing.T) {
	r := runStaleStart(t)
	liveConfigWrite(t, r.root, strings.Replace(liveConfigToml(r.worktrees, 1, "8.0"), "max_parallel = 1", `max_parallel = "many"`, 1))
	r.check(t)
	r.check(t) // returns once the first check finished
	r.check(t)
	if st := r.lockStale(t); st != "" {
		t.Fatalf("an invalid value marked the run stale: %q", st)
	}
	out := r.stdout.String()
	if n := strings.Count(out, "failed to load, keeping the previous config"); n != 1 {
		t.Fatalf("%d warning lines, want 1\n%s", n, out)
	}
	if strings.Contains(out, "restart it") {
		t.Fatalf("an invalid value printed a stale line\n%s", out)
	}
}

func TestRunStaleNothingChangedNeverMarksTheLock(t *testing.T) {
	r := runStaleStart(t)
	r.check(t)
	r.check(t)
	r.check(t)
	if st := r.lockStale(t); st != "" {
		t.Fatalf("an unchanged run was marked stale: %q", st)
	}
	if out := r.stdout.String(); strings.Contains(out, "restart it") || strings.Contains(out, "cannot watch") {
		t.Fatalf("unexpected stale output\n%s", out)
	}
}

func TestRunStaleNewerSchemaMarksTheLockAndStopsTheRun(t *testing.T) {
	r := runStaleStart(t)
	s := wrdStore(t, r.root)
	if err := store.SimulateNewerSchema(context.Background(), s, store.LatestVersion+1, store.LatestVersion+1); err != nil {
		t.Fatal(err)
	}
	r.check(t)
	// The blocked agent keeps the run, and so its lock, up after the stop.
	testenv.EventuallyUntil(t, "the lock to be marked stale", func() bool { return r.lockStale(t) != "" }, r.end())
	if st := r.lockStale(t); !strings.Contains(st, "migrated by a newer mill") {
		t.Fatalf("stale reason %q does not name the newer schema", st)
	}
	close(r.release)
	r.finished.Do(func() {})
	if code := testenv.ReceiveUntil(t, "the run to end", r.done, r.end()); code != ExitSchemaNewer {
		t.Fatalf("mill run exit = %d, want %d", code, ExitSchemaNewer)
	}
	if n := strings.Count(r.stdout.String(), "mill run: the mill database was migrated by a newer mill"); n != 1 {
		t.Fatalf("%d schema lines, want 1\n%s", n, r.stdout.String())
	}
}

func TestStaleSchemaReadFailurePrintsOnceAndIsNoFinding(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil { // a closed store cannot read its schema version
		t.Fatal(err)
	}
	guard := &schemaGuard{}
	guard.opened(s)
	out := &syncBuffer{}
	env := Env{Stdout: out, schema: guard}
	last := ""
	for range 3 {
		if newer := schemaFinding(ctx, env, &last); newer != nil {
			t.Fatalf("a read failure was a newer-schema finding: %v", newer)
		}
	}
	if n := strings.Count(out.String(), "checking the mill database for a newer schema failed"); n != 1 {
		t.Fatalf("%d read failure lines, want 1\n%s", n, out.String())
	}
}
