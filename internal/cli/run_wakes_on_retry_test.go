package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rwkSteps are the fake agent steps of a task whose gate runs three times.
const rwkSteps = `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}},
                    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w2\n"}},
                    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w3\n"}}],
    "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`

// rwkPlan approves rwPlan as the next goal of root, with a check that passes only once the
// returned file exists.
func rwkPlan(t *testing.T, root, goal string) (gate string) {
	t.Helper()
	gate = filepath.Join(t.TempDir(), "go")
	plan := strings.Replace(rwPlan, `"test -f w.txt"`, `"test -f `+gate+`"`, 1)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", goal); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	return gate
}

// rwkStart starts `mill run args...` with watching enabled and millisecond polls.
func rwkStart(t *testing.T, ctx context.Context, root string, args ...string) (*blockedUpBuffer, <-chan result, testenv.End) {
	t.Helper()
	out := &blockedUpBuffer{}
	env := Env{Stdout: out, Stderr: out, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: true}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("output:\n%s", out.String())
		}
	})
	done, end := swuGo("mill run returned", func() result {
		return result{code: Run(ctx, env, append([]string{"run"}, args...)), stdout: out.String()}
	})
	// The run ends before the test's directories are removed.
	t.Cleanup(func() { <-end.C })
	return out, done, end
}

// rwkBlocked waits until the scheduler has ended goal as blocked n times; its tasks' claims are
// free then.
func rwkBlocked(t *testing.T, out *blockedUpBuffer, goal string, n int, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "goal "+goal+" blocked", func() bool {
		return strings.Count(out.String(), "goal "+goal+": blocked:") >= n
	}, end)
}

func rwkCommand(t *testing.T, root string, args ...string) {
	t.Helper()
	if r := run(t, root, nil, args...); r.code != ExitOK {
		t.Fatalf("mill %v: %+v", args, r)
	}
}

func rwkOpenGate(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// rwkRepo makes a repo with publish = "manual" holding fanInPlan approved as g1, whose task a
// runs the implementer step aStep, and a gated rwPlan approved as g2.
func rwkRepo(t *testing.T, aStep string) (root, gate string) {
	t.Helper()
	a := taskSteps(`{"a.txt": "a\n"}`)
	if aStep != "" {
		a = aStep
	}
	root = goalRepo(t, `{"tasks": {"g1/a": `+a+`,
		"g1/b": `+taskSteps(`{"b.txt": "b\n"}`)+`,
		"g1/c": `+taskSteps(`{"c.txt": "c\n"}`)+`,
		"g2/a": `+rwkSteps+`}}`, "")
	return root, rwkPlan(t, root, "g2")
}

func TestRunWakesOnEveryTaskRetry(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		args []string
	}{{"run of one goal", []string{"g2"}}, {"run of every goal", nil}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root, gate := rwkRepo(t, "")
			ctx, cancel := context.WithCancel(testenv.HangContext(t))
			defer cancel()
			out, done, end := rwkStart(t, ctx, root, c.args...)
			s := openTestStore(t, root)

			rwkBlocked(t, out, "g2", 1, end)
			testenv.EventuallyUntil(t, "the run waits for the operator", func() bool {
				return strings.Contains(out.String(), blockedUpWaitLine)
			}, end)
			// The first retry fails the gate again: the run must take the second one too.
			rwkCommand(t, root, "task", "retry", "g2/a")
			rwkBlocked(t, out, "g2", 2, end)
			if !rwLockHeld(t, root) {
				t.Error("the run lock is free while the run waits for the operator")
			}
			rwkOpenGate(t, gate)
			rwkCommand(t, root, "task", "retry", "g2/a")

			r := testenv.Receive(t, "the run's end after the retried task verified", done)
			if st := blockedUpTask(t, s, "g2/a"); st != store.TaskVerified {
				t.Errorf("g2/a = %s, want verified:\n%s", st, r.stdout)
			}
			if n := implementerAttempts(t, s, "g2/a"); n != 3 {
				t.Errorf("implementer attempts = %d, want 3", n)
			}
		})
	}
}

func TestRunWakesOnRetryWhileOtherGoalsStillRun(t *testing.T) {
	t.Parallel()
	release := filepath.Join(t.TempDir(), "release")
	root, gate := rwkRepo(t, `{"implementer": [{"shell": "while [ ! -e `+release+` ]; do sleep 0.01; done",
		"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
		"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`)
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := rwkStart(t, ctx, root)
	s := openTestStore(t, root)

	rwkBlocked(t, out, "g2", 1, end)
	if st := blockedUpTask(t, s, "g1/a"); st != store.TaskRunning {
		t.Fatalf("g1/a = %s, want running while g2 is blocked", st)
	}
	rwkOpenGate(t, gate)
	rwkCommand(t, root, "task", "retry", "g2/a")
	testenv.EventuallyUntil(t, "the retried task verifies while g1/a still runs", func() bool {
		return blockedUpTask(t, s, "g2/a") == store.TaskVerified
	}, end)
	testenv.EventuallyUntil(t, "the run takes g2 up again and ends it done", func() bool {
		return strings.Contains(out.String(), "goal g2: done")
	}, end)
	if st := blockedUpTask(t, s, "g1/a"); st != store.TaskRunning {
		t.Errorf("g1/a = %s, want still running", st)
	}
	rwkOpenGate(t, release)
	testenv.Receive(t, "the run's end", done)
}

func TestRunWakesOnTaskGrant(t *testing.T) {
	t.Parallel()
	// An S attempt may use $1.00; the task budget of $0.50 blocks before the first one.
	root := grantRepo(t, "[budget]\nverifier_share = 1.0\n[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 0.5\n")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := rwkStart(t, ctx, root, "g1")
	s := openTestStore(t, root)

	rwkBlocked(t, out, "g1", 1, end)
	testenv.EventuallyUntil(t, "the run waits for the operator", func() bool {
		return strings.Contains(out.String(), "waiting for the operator")
	}, end)
	// The first grant covers one attempt and no verifier: the task blocks again.
	rwkCommand(t, root, "task", "grant", "g1/a")
	rwkBlocked(t, out, "g1", 2, end)
	if n := implementerAttempts(t, s, "g1/a"); n != 1 {
		t.Fatalf("attempts after the first grant = %d, want 1", n)
	}
	rwkCommand(t, root, "task", "grant", "g1/a")

	r := testenv.Receive(t, "the run's end after the granted task verified", done)
	if st := blockedUpTask(t, s, "g1/a"); st != store.TaskVerified {
		t.Errorf("g1/a = %s, want verified:\n%s", st, r.stdout)
	}
}

func TestRunWakesOfferOnlyTasksWithNewerStatusEvents(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	ctx := context.Background()
	s := openTestStore(t, root)
	offered := map[string]int64{}
	offer := func() []string {
		t.Helper()
		ready, err := readyPendingTasks(ctx, s, "g2")
		if err != nil {
			t.Fatal(err)
		}
		goals, err := offerReady(ctx, s, ready, offered)
		if err != nil {
			t.Fatal(err)
		}
		return goals
	}
	if got := offer(); !slices.Equal(got, []string{"g2"}) {
		t.Fatalf("a new ready task: offered %q, want g2", got)
	}
	// A task the scheduler could not start stays ready with no newer event.
	if got := offer(); len(got) != 0 {
		t.Fatalf("an unchanged task: offered %q, want none", got)
	}
	// Blocked and put back between two looks: never seen in a non-ready state.
	needsClearBlock(t, root, nil)
	if err := s.RetryTask(ctx, "g2/a"); err != nil {
		t.Fatal(err)
	}
	if got := offer(); !slices.Equal(got, []string{"g2"}) {
		t.Fatalf("a retried task: offered %q, want g2", got)
	}
	if got := offer(); len(got) != 0 {
		t.Fatalf("the retried task again: offered %q, want none", got)
	}
}
