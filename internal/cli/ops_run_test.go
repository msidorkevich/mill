package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// opsRunScript scripts the tasks of goal g1 (fan-in plan) and goals g2 and g3 (chain plan).
const opsRunScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/c": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g2/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g2/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g3/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g3/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// opsRunRepo has the approved goals g1 (fan-in plan) and, for each of more, one more
// approved chain-plan goal (g2, g3, ...), with every task pending, and extraCfg in its config.
func opsRunRepo(t *testing.T, extraCfg string, more int) string {
	t.Helper()
	root := goalRepo(t, opsRunScript, extraCfg)
	for i := range more {
		g := fmt.Sprintf("g%d", i+2)
		if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
		if r := run(t, root, nil, "plan", "approve", g); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", g, r)
		}
	}
	return root
}

// opsRunAction is the operator action of goal g, recorded from the CLI.
func opsRunAction(g, action string) opsCmdAction {
	return opsCmdAction{Goal: g, Action: action, Origin: store.OpOriginCLI}
}

// opsRunAsync runs mill in root with env under ctx in a goroutine; the returned channel
// receives the exit code.
func opsRunAsync(ctx context.Context, root string, env Env, args ...string) (<-chan int, *bytes.Buffer, *bytes.Buffer) {
	done, _, out, errb := swuOpsRunAsync(ctx, root, env, args...)
	return done, out, errb
}

// swuOpsRunAsync is opsRunAsync that also returns the End of waits for a state mill should
// reach: it is closed once mill has returned.
func swuOpsRunAsync(ctx context.Context, root string, env Env, args ...string) (<-chan int, testenv.End, *bytes.Buffer, *bytes.Buffer) {
	var out, errb bytes.Buffer
	env.Stdout, env.Stderr, env.Dir = &lockedWriter{w: &out}, &lockedWriter{w: &errb}, root
	done, end := swuGo("mill "+strings.Join(args, " ")+" returned", func() int { return Run(ctx, env, args) })
	return done, end, &out, &errb
}

// opsRunBlockingWait is a keep wait that reports on waiting each time it starts waiting and
// returns only when ctx is cancelled.
func opsRunBlockingWait(waiting chan<- struct{}) func(context.Context, time.Duration) bool {
	return func(ctx context.Context, _ time.Duration) bool {
		select {
		case waiting <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return false
	}
}

// opsRunAwait waits for a value on ch, failing the test naming what only when the test
// binary is about to reach its deadline.
func opsRunAwait[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	return testenv.Receive(t, what, ch)
}

// opsRunKilled returns the goals of the killed events in the store of root.
func opsRunKilled(t *testing.T, root string) []string {
	t.Helper()
	var goals []string
	for _, a := range opsCmdActions(t, root) {
		if a.Action == store.OpKilled {
			goals = append(goals, a.Goal)
		}
	}
	return goals
}

// opsRunWantAfter checks that the operator actions in the store of root are setup followed
// by want.
func opsRunWantAfter(t *testing.T, root string, setup []opsCmdAction, want ...opsCmdAction) {
	t.Helper()
	opsCmdWant(t, root, append(slices.Clone(setup), want...)...)
}

func TestRetryBlockedRecordsOneRetryPerGoal(t *testing.T) {
	t.Parallel()
	root := opsRunRepo(t, "", 2)
	setStatus(t, root, "g1/a", store.TaskBlocked)
	setStatus(t, root, "g2/a", store.TaskFailed)
	setStatus(t, root, "g2/b", store.TaskBlocked)
	// g3 has unfinished work but nothing to retry.

	r := runEnv(t, root, opsCmdEnv(""), "run", "--retry-blocked")
	if strings.Contains(r.stderr, "not recorded") {
		t.Fatalf("run --retry-blocked reported a recording failure: %+v", r)
	}
	opsCmdWant(t, root, opsRunAction("g1", store.OpRetry), opsRunAction("g2", store.OpRetry))

	// A named goal is retried alone.
	setStatus(t, root, "g3/a", store.TaskBlocked)
	runEnv(t, root, opsCmdEnv(""), "run", "g3", "--retry-blocked")
	opsCmdWant(t, root, opsRunAction("g1", store.OpRetry), opsRunAction("g2", store.OpRetry), opsRunAction("g3", store.OpRetry))
}

func TestRetryRequestToRunningSchedulerRecordsOneRetry(t *testing.T) {
	t.Parallel()
	root := opsRunRepo(t, "publish = \"auto\"\n", 0)
	addRemote(t, root)
	// a is blocked before the run: the run publishes b and then watches g1 with a blocked.
	setStatus(t, root, "g1/a", store.TaskBlocked)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	env := opsCmdEnv("")
	env.RunWatch, env.KeepWait = true, opsRunBlockingWait(waiting)
	done, end, out, errb := swuOpsRunAsync(ctx, root, env, "run", "g1")
	testenv.ReceiveUntil(t, "the run to watch g1", waiting, end)

	r := runEnv(t, root, opsCmdEnv(""), "run", "g1", "--retry-blocked")
	if r.code != ExitOK || !strings.Contains(r.stdout, fmt.Sprintf("running scheduler (pid %d)", os.Getpid())) {
		t.Fatalf("run g1 --retry-blocked while the run watches: %+v", r)
	}
	opsCmdWant(t, root, opsRunAction("g1", store.OpRunStart), opsRunAction("g1", store.OpRetry))

	cancel()
	// g1 stays blocked: the run exits not verified, and records only its kill.
	if code := opsRunAwait(t, "the run to end", done); code != ExitNotVerified {
		t.Fatalf("run g1 = %d\n%s\n%s", code, out, errb)
	}
	opsCmdWant(t, root, opsRunAction("g1", store.OpRunStart), opsRunAction("g1", store.OpRetry), opsRunAction("g1", store.OpKilled))

	// A scheduler that applies the request when it starts records only its own start.
	root = opsRunRepo(t, "", 0)
	setStatus(t, root, "g1/a", store.TaskBlocked)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	if r := runEnv(t, root, opsCmdEnv(""), "run", "--retry-blocked"); r.code != ExitOK {
		t.Fatalf("run --retry-blocked while a scheduler runs: %+v", r)
	}
	if err := l.Release(); err != nil {
		t.Fatal(err)
	}
	opsCmdWant(t, root, opsRunAction("g1", store.OpRetry))
	r = runEnv(t, root, opsCmdEnv(""), "run")
	if !strings.Contains(r.stdout, "g1/a: back to pending") {
		t.Fatalf("the run did not apply the retry request: %+v", r)
	}
	opsCmdWant(t, root, opsRunAction("g1", store.OpRetry), opsRunAction("g1", store.OpRunStart))
}

func TestRunStartedByHandRecordsRunStart(t *testing.T) {
	t.Parallel()
	root := opsRunRepo(t, "", 2)
	if r := runEnv(t, root, opsCmdEnv(""), "run", "g2"); r.code != ExitOK {
		t.Fatalf("run g2: %+v", r)
	}
	opsCmdWant(t, root, opsRunAction("g2", store.OpRunStart))

	// Without a goal every goal with unfinished work is recorded: verified tasks have not
	// landed yet.
	if r := runEnv(t, root, opsCmdEnv(""), "run"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	opsCmdWant(t, root, opsRunAction("g2", store.OpRunStart),
		opsRunAction("g1", store.OpRunStart), opsRunAction("g2", store.OpRunStart), opsRunAction("g3", store.OpRunStart))
}

func TestRunOfFinishedGoalRecordsNothing(t *testing.T) {
	t.Parallel()
	root := opsRunRepo(t, "", 1)
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		setStatus(t, root, id, store.TaskLanded)
	}
	setStatus(t, root, "g2/a", store.TaskLanded)
	setStatus(t, root, "g2/b", store.TaskDropped)

	for _, args := range [][]string{{"run", "g1"}, {"run"}} {
		if r := runEnv(t, root, opsCmdEnv(""), args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	opsCmdWant(t, root)
}

func TestWatchStartedByHandRecordsWatchStart(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	setup := opsCmdActions(t, root) // the run that set the repository up
	// The wait ends each watch after its first pass, without a signal.
	env := opsCmdEnv("")
	env.KeepWait = func(context.Context, time.Duration) bool { return false }

	if r := runEnv(t, root, env, "keep", "--watch"); r.code != ExitOK {
		t.Fatalf("keep --watch: %+v", r)
	}
	opsRunWantAfter(t, root, setup, opsRunAction("g1", store.OpWatchStart), opsRunAction("g2", store.OpWatchStart))

	if r := runEnv(t, root, env, "keep", "g2", "--watch"); r.code != ExitOK {
		t.Fatalf("keep g2 --watch: %+v", r)
	}
	opsRunWantAfter(t, root, setup, opsRunAction("g1", store.OpWatchStart), opsRunAction("g2", store.OpWatchStart),
		opsRunAction("g2", store.OpWatchStart))
}

func TestAutoWatchRecordsNothing(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	setup := opsCmdActions(t, root) // the run that set the repository up
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	env := opsCmdEnv(store.OpOriginAuto)
	env.KeepWait = opsRunBlockingWait(waiting)
	done, end, out, errb := swuOpsRunAsync(ctx, root, env, "keep", "--watch")
	testenv.ReceiveUntil(t, "the watch to wait", waiting, end)
	cancel()
	if code := opsRunAwait(t, "the watch to end", done); code != ExitOK {
		t.Fatalf("keep --watch = %d\n%s\n%s", code, out, errb)
	}
	opsRunWantAfter(t, root, setup)
}

func TestCancelledRunRecordsKilled(t *testing.T) {
	t.Parallel()
	root := opsRunRepo(t, "publish = \"auto\"\n", 1)
	addRemote(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waiting := make(chan struct{}, 1)
	env := opsCmdEnv("")
	env.RunWatch, env.KeepWait = true, opsRunBlockingWait(waiting)
	done, end, out, errb := swuOpsRunAsync(ctx, root, env, "run")
	testenv.ReceiveUntil(t, "the run to watch its published goals", waiting, end)
	if k := opsRunKilled(t, root); len(k) != 0 {
		t.Fatalf("killed events before the cancel: %v", k)
	}

	cancel()
	testenv.EventuallyUntil(t, "a killed event for each goal", func() bool { return len(opsRunKilled(t, root)) >= 2 }, end)
	opsRunAwait(t, "the run to end", done)
	opsCmdWant(t, root,
		opsRunAction("g1", store.OpRunStart), opsRunAction("g2", store.OpRunStart),
		opsRunAction("g1", store.OpKilled), opsRunAction("g2", store.OpKilled))
	if t.Failed() {
		t.Logf("stdout:\n%s\nstderr:\n%s", out, errb)
	}
}

func TestCancelledWatchRecordsKilled(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	setup := opsCmdActions(t, root) // the run that set the repository up
	for _, args := range [][]string{{"keep", "--watch"}, {"keep", "g1", "--watch"}} {
		ctx, cancel := context.WithCancel(context.Background())
		waiting := make(chan struct{}, 1)
		env := opsCmdEnv("")
		env.KeepWait = opsRunBlockingWait(waiting)
		before := len(opsRunKilled(t, root))
		done, end, out, errb := swuOpsRunAsync(ctx, root, env, args...)
		testenv.ReceiveUntil(t, "the watch to wait", waiting, end)
		cancel()
		want := 2
		if len(args) == 3 {
			want = 1
		}
		testenv.EventuallyUntil(t, "a killed event for each watched goal", func() bool { return len(opsRunKilled(t, root)) >= before+want }, end)
		if code := opsRunAwait(t, "the watch to end", done); code != ExitOK {
			t.Fatalf("%v = %d\n%s\n%s", args, code, out, errb)
		}
	}
	opsRunWantAfter(t, root, setup,
		opsRunAction("g1", store.OpWatchStart), opsRunAction("g2", store.OpWatchStart),
		opsRunAction("g1", store.OpKilled), opsRunAction("g2", store.OpKilled),
		opsRunAction("g1", store.OpWatchStart), opsRunAction("g1", store.OpKilled))
	if k := opsRunKilled(t, root); !slices.Equal(k, []string{"g1", "g2", "g1"}) {
		t.Errorf("killed goals = %v", k)
	}
}
