package publish

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/testenv"
)

// joinCtx is the context of a run whose executor runs gate commands.
func joinCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return pipeline.WithGateEnd(ctx, make(chan struct{}))
}

// joinExecutor runs the queued gate commands of o until the test ends. Its end is the signal
// of waits on what it runs.
func joinExecutor(t *testing.T, o Options) testenv.End {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	ex := &gatecmd.Executor{Claimer: store.NewClaimer("test"), Poll: time.Millisecond,
		Deps: gatecmd.Deps{Store: o.Store, Config: func() config.Config { return o.Cfg }, Paths: o.Paths,
			Host: host.NewExec(), Home: t.TempDir(), LoadProbe: LoadWaitSystem()}}
	go func() {
		defer close(done)
		if err := ex.Run(ctx); err != nil {
			t.Errorf("executor: %v", err)
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return testenv.End{What: "the gate executor returned", C: done}
}

type joinResult struct {
	g   gate.Result
	err error
}

// joinStart runs GateAtHead in the background; the end closes when it returns.
func joinStart(ctx context.Context, o Options, tk store.Task, br store.Branch, phase string) (<-chan joinResult, testenv.End) {
	res, done := make(chan joinResult, 1), make(chan struct{})
	go func() {
		defer close(done)
		g, err := GateAtHead(ctx, o, tk, br, phase)
		res <- joinResult{g, err}
	}()
	return res, testenv.End{What: "GateAtHead returned", C: done}
}

// joinFixture is gateReuseFixture whose gate, once it has counted its run, waits for the file
// the returned release writes.
func joinFixture(t *testing.T) (o Options, tk store.Task, br store.Branch, counter string, release func()) {
	t.Helper()
	o, tk, br, counter, out := gateReuseFixture(t)
	o.Out = &lockedBuffer{b: out}
	o.GateSlotPoll = time.Millisecond
	dir := t.TempDir()
	o.Cfg.CheckCmd += "; " + testenv.WaitForFileUntilGoneScript(dir, "go")
	return o, tk, br, counter, func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func joinQueue(t *testing.T, s *store.Store) []store.Command {
	t.Helper()
	q, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return q
}

// joinWaiting waits until GateAtHead says it waits for a gate command.
func joinWaiting(t *testing.T, o Options, end testenv.End) {
	t.Helper()
	b := o.Out.(*lockedBuffer)
	testenv.EventuallyUntil(t, "GateAtHead to wait for a gate command", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return strings.Contains(b.b.String(), "t1: waiting for gate command ")
	}, end)
}

func TestPublishGateJoinsTheCommandOfTheHead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		running, fail bool
	}{{"queued", false, false}, {"running", true, false}, {"running and red", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o, tk, br, counter, release := joinFixture(t)
			if tc.fail {
				o.Cfg.CheckCmd += "; exit 1"
			}
			ctx := joinCtx(t)
			in, err := gateInput(ctx, o, tk, br, "keeper", "")
			if err != nil {
				t.Fatal(err)
			}
			in.Dir, in.Root = "", o.Paths.Root
			id, err := gatecmd.Queue(ctx, o.Store, in, 1, "restack", time.Unix(0, 0))
			if err != nil {
				t.Fatal(err)
			}
			if tc.running {
				end := joinExecutor(t, o)
				testenv.EventuallyUntil(t, "the keeper's gate to run", func() bool { return gateReuseRuns(t, counter) == 1 }, end)
			}
			res, end := joinStart(ctx, o, tk, br, "publish")
			joinWaiting(t, o, end)
			if q := joinQueue(t, o.Store); len(q) != 1 || q[0].ID != id {
				t.Fatalf("queue = %+v, want only command %d", q, id)
			}
			release()
			if !tc.running {
				if n := gateReuseRuns(t, counter); n != 0 {
					t.Fatalf("gate ran %d times while its command was queued", n)
				}
				joinExecutor(t, o)
			}
			r := testenv.Receive(t, "the gate's result", res)
			if r.err != nil || r.g.Passed == tc.fail {
				t.Fatalf("gate = %+v, %v; want passed %v", r.g, r.err, !tc.fail)
			}
			want := 1
			if tc.fail {
				want = 2 // the command re-runs its failure once
			}
			if n := gateReuseRuns(t, counter); n != want {
				t.Fatalf("check_cmd ran %d times, want %d", n, want)
			}
			if last, ok, err := o.Store.LatestFinishedCommand(ctx, store.CommandGate, "t1"); err != nil || !ok || last.ID != id {
				t.Fatalf("last gate command = %+v, %v, %v; want %d", last, ok, err, id)
			}
			if d := gateReuseLastGateEvent(t, o.Store, "t1"); d["publish"] != true || d["head"] != br.HeadSHA || d["reused"] != nil {
				t.Fatalf("gate event = %v", d)
			}
		})
	}
}

func TestPublishGateJoinsQueueWithOneLabelledCommandThenReusesItsPass(t *testing.T) {
	t.Parallel()
	o, tk, br, counter, release := joinFixture(t)
	var steps []string
	o.GateActivity = func(s string) error { steps = append(steps, s); return nil }
	ctx := joinCtx(t)
	res, end := joinStart(ctx, o, tk, br, "publish")
	joinWaiting(t, o, end)
	check := func(state string) {
		t.Helper()
		q := joinQueue(t, o.Store)
		if len(q) != 1 || q[0].State != state || q[0].Kind != store.CommandGate || !strings.Contains(string(q[0].Input), `"label":"t1 publish gate"`) {
			t.Fatalf("queue = %+v, want one %s `t1 publish gate`", q, state)
		}
	}
	check(store.CommandQueued)
	ex := joinExecutor(t, o)
	testenv.EventuallyUntil(t, "the gate to run", func() bool { return gateReuseRuns(t, counter) == 1 }, ex)
	check(store.CommandRunning)
	release()
	if r := testenv.Receive(t, "the gate's result", res); r.err != nil || !r.g.Passed {
		t.Fatalf("gate = %+v, %v", r.g, r.err)
	}
	if got := strings.Join(steps, ","); got != "waiting for gate" {
		t.Errorf("activity = %q, want only waiting for gate", got)
	}
	g, err := GateAtHead(ctx, o, tk, br, "publish")
	if err != nil || !g.Passed || gateReuseRuns(t, counter) != 1 || len(joinQueue(t, o.Store)) != 0 {
		t.Fatalf("second gate = %+v, %v; want the pass reused without a command", g, err)
	}
	if d := gateReuseLastGateEvent(t, o.Store, "t1"); d["reused"] != true {
		t.Errorf("gate event = %v, want it reused", d)
	}
}

func TestPublishGateJoinsARunningCommandWithoutWaitingForTheLoad(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	o, tk, br, counter, release := joinFixture(t)
	ctx := joinCtx(t)
	in, err := gateInput(ctx, o, tk, br, "keeper", "")
	if err != nil {
		t.Fatal(err)
	}
	in.Dir, in.Root = "", o.Paths.Root
	if _, err := gatecmd.Queue(ctx, o.Store, in, 1, "restack", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	ex := joinExecutor(t, o)
	testenv.EventuallyUntil(t, "the keeper's gate to run", func() bool { return gateReuseRuns(t, counter) == 1 }, ex)
	// The running gate loads the machine above the limit for as long as the test runs.
	maxLoad := 1.0
	o.Cfg.GateMaxLoad, o.Cfg.GateLoadWait = &maxLoad, config.Duration{Duration: 1000 * time.Hour}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = []float64{99}
	o.LoadProbe, o.LoadPoll = fake, time.Millisecond
	res, end := joinStart(ctx, o, tk, br, "publish")
	joinWaiting(t, o, end)
	release()
	if r := testenv.Receive(t, "the gate's result", res); r.err != nil || !r.g.Passed {
		t.Fatalf("gate = %+v, %v", r.g, r.err)
	}
	if n := gateReuseRuns(t, counter); n != 1 {
		t.Fatalf("check_cmd ran %d times, want once", n)
	}
}

func TestPublishGateJoinsAdvancesTheMovePhaseWithTheCommand(t *testing.T) {
	t.Parallel()
	o, tk, br, counter, release := joinFixture(t)
	ctx := joinCtx(t)
	if err := o.Store.ClaimTasks(ctx, store.NewClaimer("sync"), []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.SetMovePhase(ctx, "t1", store.MovePhaseRebasing("main"), ""); err != nil {
		t.Fatal(err)
	}
	res, end := joinStart(ctx, o, tk, br, "sync")
	testenv.EventuallyUntil(t, "the move to wait for the gate slot", func() bool {
		return gmpClaim(t, o.Store).MovePhase == store.MovePhaseWaitingForSlot
	}, end)
	ex := joinExecutor(t, o)
	testenv.EventuallyUntil(t, "the gate to run", func() bool { return gateReuseRuns(t, counter) == 1 }, ex)
	testenv.EventuallyUntil(t, "the move to gate", func() bool {
		return gmpClaim(t, o.Store).MovePhase == store.MovePhaseGating
	}, end)
	if got, want := gmpClaim(t, o.Store).MoveLogDir, filepath.Join(o.Paths.Runs, "t1", "sync"); got != want {
		t.Errorf("move log dir = %q, want %q", got, want)
	}
	release()
	if r := testenv.Receive(t, "the gate's result", res); r.err != nil || !r.g.Passed {
		t.Fatalf("gate = %+v, %v", r.g, r.err)
	}
}

func TestPublishGateJoinsCommandPassingAfterAGoTestDeadlineIsNotFlaky(t *testing.T) {
	t.Parallel()
	o, tk, br, _, _ := gateReuseFixture(t)
	o.Cfg.GateRerun = true
	o.GateSlotPoll = time.Millisecond
	ran := testenv.Quote(filepath.Join(t.TempDir(), "ran"))
	o.Cfg.CheckCmd = "if [ -e " + ran + " ]; then exit 0; fi; touch " + ran + `; printf -- '--- FAIL: TestWaits (1190.00s)\npanic: test timed out after 20m0s\nFAIL\texample.com/pkg\t1200.01s\n'; exit 1`
	joinExecutor(t, o)
	g, err := GateAtHead(joinCtx(t), o, tk, br, "publish")
	if err != nil || !g.Passed {
		t.Fatalf("gate = %+v, %v; want a pass: the deadline is the machine's load", g, err)
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 0 {
		t.Errorf("gate-flaky events = %v, want none", evs)
	}
}

func TestPublishGateJoinsCancelledWaitLeavesTheCommandQueued(t *testing.T) {
	t.Parallel()
	o, tk, br, counter, _ := joinFixture(t)
	ctx, cancel := context.WithCancel(joinCtx(t))
	defer cancel()
	res, end := joinStart(ctx, o, tk, br, "publish")
	joinWaiting(t, o, end)
	cancel()
	if r := testenv.Receive(t, "the cancelled wait to end", res); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", r.err)
	}
	if q := joinQueue(t, o.Store); len(q) != 1 || q[0].State != store.CommandQueued {
		t.Fatalf("queue = %+v, want the command still queued", q)
	}
	if n := gateReuseRuns(t, counter); n != 0 {
		t.Fatalf("check_cmd ran %d times, want 0", n)
	}
}

func TestPublishGateJoinsNothingWithoutAnExecutor(t *testing.T) {
	t.Parallel()
	o, tk, br, counter, release := joinFixture(t)
	release()
	g, err := GateAtHead(context.Background(), o, tk, br, "publish")
	if err != nil || !g.Passed || gateReuseRuns(t, counter) != 1 {
		t.Fatalf("gate = %+v, %v; want it run at once", g, err)
	}
	if c, ok, err := o.Store.LatestFinishedCommand(context.Background(), store.CommandGate, "t1"); err != nil || ok || len(joinQueue(t, o.Store)) != 0 {
		t.Fatalf("gate command = %+v, %v, %v; want none", c, ok, err)
	}
}

func TestPublishGateJoinsFlakyCommandIsAFlakyGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, phase string
		rerun       bool
	}{{"held", "publish", true}, {"rebase passes", PhaseRebase, true}, {"gate_rerun off is red", "publish", false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o, tk, br, _ := flakyFixture(t, "exit 0")
			o.Cfg.GateRerun = tc.rerun
			o.GateSlotPoll = time.Millisecond
			joinExecutor(t, o)
			g, err := GateAtHead(joinCtx(t), o, tk, br, tc.phase)
			events := flakyEvents(t, o.Store)
			var fe *FlakyGateError
			switch {
			case !tc.rerun:
				if err != nil || g.Passed || len(events) != 0 {
					t.Fatalf("gate = %+v, %v, events %v; want it red", g, err, events)
				}
			case tc.phase == PhaseRebase:
				if err != nil || !g.Passed || len(events) != 1 {
					t.Fatalf("gate = %+v, %v, events %v; want a pass", g, err, events)
				}
			default:
				if !errors.As(err, &fe) || len(events) != 1 || len(fe.Goals) != 1 || strings.Join(fe.Tests[flakyReport], ",") != "TestA" {
					t.Fatalf("gate = %+v, %v (%+v), events %v; want a flaky gate naming TestA", g, err, fe, events)
				}
			}
		})
	}
}

// joinFailing is a gate command that fails TestA on its first run and then runs next, with $n
// the number of the run.
func joinFailing(t *testing.T, next string) string {
	t.Helper()
	runs := testenv.Quote(filepath.Join(t.TempDir(), "runs"))
	return "echo >> " + runs + "; n=$(wc -l < " + runs + "); fail() { printf -- '--- FAIL: %s (0.00s)\\nFAIL\\texample.com/a\\t0.01s\\n' $1; exit 1; }; " +
		"[ $n -gt 1 ] || fail TestA; " + next
}

// joinTriaged runs GateAtHead for br's head through an executor. With joined the gate command
// it waits for is one the keeper queued before.
func joinTriaged(t *testing.T, o Options, tk store.Task, br store.Branch, phase string, joined bool) (gate.Result, error) {
	t.Helper()
	ctx := joinCtx(t)
	if joined {
		in, err := gateInput(ctx, o, tk, br, "keeper", "")
		if err != nil {
			t.Fatal(err)
		}
		in.Dir, in.Root = "", o.Paths.Root
		if _, err := gatecmd.Queue(ctx, o.Store, in, 1, "restack", time.Unix(0, 0)); err != nil {
			t.Fatal(err)
		}
	}
	res, end := joinStart(ctx, o, tk, br, phase)
	joinWaiting(t, o, end)
	if q := joinQueue(t, o.Store); len(q) != 1 || (q[0].Reason == "restack") != joined {
		t.Fatalf("queue = %+v, want one gate command, the keeper's: %v", q, joined)
	}
	joinExecutor(t, o)
	r := testenv.Receive(t, "the gate's result", res)
	return r.g, r.err
}

func TestPublishGateJoinsAThirdRunDecidesWhenTwoRunsFailOnDifferentTests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, phase, third string
		joined             bool
		flaky              string // the flaky tests; "" means the gate is red
	}{
		{"third run passes", "publish", "exit 0", false, "TestA,TestB"},
		{"third run passes, keeper's command", "publish", "exit 0", true, "TestA,TestB"},
		{"third run fails only on a new test", "publish", "fail TestC", false, "TestA,TestB,TestC"},
		{"third run passes, rebase", PhaseRebase, "exit 0", false, "TestA,TestB"},
		{"third run repeats a failure", "publish", "fail TestB", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o, tk, br, _, _ := joinFixture(t)
			o.Cfg.GateRerun = true
			cmd := joinFailing(t, "[ $n -gt 2 ] || fail TestB; "+tc.third)
			o.Cfg.CheckCmd = cmd
			g, err := joinTriaged(t, o, tk, br, tc.phase, tc.joined)
			events := flakyEvents(t, o.Store)
			var fe *FlakyGateError
			switch {
			case tc.flaky == "":
				if err != nil || g.Passed || len(events) != 0 {
					t.Fatalf("gate = %+v, %v, events %v; want it red", g, err, events)
				}
			case tc.phase == PhaseRebase:
				if err != nil || !g.Passed || len(events) != 1 {
					t.Fatalf("gate = %+v, %v, events %v; want a pass and its flaky event", g, err, events)
				}
			default:
				if !errors.As(err, &fe) || len(events) != 1 || len(fe.Goals) != 1 || strings.Join(fe.Tests[cmd], ",") != tc.flaky {
					t.Fatalf("gate = %+v, %v (%+v), events %v; want a flaky gate naming %s", g, err, fe, events, tc.flaky)
				}
			}
		})
	}
}

func TestPublishGateJoinsRedGateStillReportsItsFlakyCommand(t *testing.T) {
	t.Parallel()
	for _, joined := range []bool{false, true} {
		t.Run(map[bool]string{false: "own command", true: "keeper's command"}[joined], func(t *testing.T) {
			t.Parallel()
			o, tk, br, _, _ := joinFixture(t)
			o.Cfg.GateRerun = true
			flaky := joinFailing(t, "exit 0")
			o.Cfg.CheckCmd, tk.Checks = flaky, []string{"echo broken; exit 3"}
			g, err := joinTriaged(t, o, tk, br, "publish", joined)
			if err != nil || g.Passed {
				t.Fatalf("gate = %+v, %v; want it red", g, err)
			}
			if got := FailedCommands(g); strings.Contains(got, "TestA") || !strings.Contains(got, "echo broken") {
				t.Errorf("failed commands = %q, want only the one that failed twice", got)
			}
			events := flakyEvents(t, o.Store)
			if len(events) != 1 {
				t.Fatalf("gate-flaky events = %v, want one", events)
			}
			if cmds, _ := events[0]["commands"].([]any); len(cmds) != 1 || cmds[0] != flaky {
				t.Errorf("flaky commands = %v, want only %q", events[0]["commands"], flaky)
			}
			goal, err := o.Store.GetGoal(context.Background(), "g1")
			if err != nil || goal.Title != "Fix the flaky test TestA" {
				t.Errorf("goal = %q, %v; want one that fixes TestA", goal.Title, err)
			}
		})
	}
}
