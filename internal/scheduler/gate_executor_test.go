package scheduler

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// gexSetup makes a goal with task a, held by the returned fake until released, so a run lasts
// until the test lets it end, and a real pipeline whose repository the gate commands run in.
func gexSetup(t *testing.T) (*store.Store, string, *fake, *pipeline.Pipeline, *syncBuf) {
	t.Helper()
	s, g := newGoal(t, task{id: "a"})
	out := &syncBuf{}
	p := newPipeline(t, s, runner.FakeScript{}, out)
	return s, store.TaskID(g, "a"), newFake(s, store.TaskID(g, "a")), p, out
}

// gexQueue queues a repository gate command at the head of p's repository running cmd, and
// returns its id.
func gexQueue(t *testing.T, p *pipeline.Pipeline, cmd string) int64 {
	t.Helper()
	ctx := context.Background()
	head, err := gitx.RevParse(ctx, p.Paths.Root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	id, err := gatecmd.Queue(ctx, p.Store, gatecmd.Input{Commit: head, Cmds: []string{cmd},
		Fingerprint: store.GateFingerprint(cmd, nil, nil, nil), Label: "repo", LogDir: t.TempDir(), Root: p.Paths.Root}, 0, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// gexCommand reads command id.
func gexCommand(t *testing.T, s *store.Store, id int64) store.Command {
	t.Helper()
	c, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// gexEnded reports whether command c has ended.
func gexEnded(c store.Command) bool {
	return c.State != store.CommandQueued && c.State != store.CommandRunning
}

// gexRuns counts the runs a gate command whose check appends to counter made.
func gexRuns(t *testing.T, counter string) int {
	t.Helper()
	b, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "ran\n")
}

// gexCommands is a RunOptions.Commands that runs gate commands itself (GateRunner) through
// gatecmd.RunQueued, counting its runs.
type gexCommands struct {
	s       *store.Store
	claimer store.Claimer
	deps    gatecmd.Deps
	runs    atomic.Int32
}

func (k *gexCommands) RunsGates() bool { return true }

func (k *gexCommands) Claim(ctx context.Context) (store.Command, bool, error) {
	return k.s.ClaimCommand(ctx, k.claimer, time.Now())
}

func (k *gexCommands) Run(ctx context.Context, w store.Command) error {
	_, _, err := k.RunResult(ctx, w)
	return err
}

func (k *gexCommands) RunResult(ctx context.Context, w store.Command) (string, string, error) {
	k.runs.Add(1)
	o, err := gatecmd.RunQueued(ctx, k.deps, w)
	if err != nil {
		return "", "", err
	}
	return "", "", fmt.Errorf("gate %s: %s: %w", o.Status, o.Reason, ErrCommandSkipped)
}

func TestSchedulerGateExecutorRunsQueuedGateCommand(t *testing.T) {
	t.Parallel()
	s, a, f, p, out := gexSetup(t)
	counter := filepath.Join(t.TempDir(), "counter")
	id := gexQueue(t, p, "echo ran >> "+testenv.Quote(counter))
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep, Gates: pipelineGates(p)}
	ch, end := swsRunAll(context.Background(), sch, RunOptions{PollInterval: time.Millisecond})
	f.waitStartUntil(t, end)
	testenv.EventuallyUntil(t, "the gate command to end", func() bool { return gexEnded(gexCommand(t, s, id)) }, end)
	f.release[a] <- store.TaskVerified
	r := testenv.Receive(t, "Scheduler.Run to return", ch)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out.String())
	}
	if c := gexCommand(t, s, id); c.State != store.CommandDone || c.ResultRef == "" {
		t.Errorf("gate command = %+v, want done with a result\n%s", c, out.String())
	}
	if n := gexRuns(t, counter); n != 1 {
		t.Errorf("the gate command's check ran %d times, want once", n)
	}
}

func TestSchedulerSharesGateExecutorOfCommands(t *testing.T) {
	t.Parallel()
	s, a, f, p, out := gexSetup(t)
	counter := filepath.Join(t.TempDir(), "counter")
	id := gexQueue(t, p, "echo ran >> "+testenv.Quote(counter))
	deps, err := pipelineGates(p)()
	if err != nil {
		t.Fatal(err)
	}
	kw := &gexCommands{s: s, claimer: store.NewClaimer("run"), deps: deps}
	var gatesCalled atomic.Int32
	gates := func() (gatecmd.Deps, error) {
		gatesCalled.Add(1)
		return deps, nil
	}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep, Gates: gates}
	ch, end := swsRunAll(context.Background(), sch, RunOptions{PollInterval: time.Millisecond, Commands: kw})
	f.waitStartUntil(t, end)
	testenv.EventuallyUntil(t, "the gate command to end", func() bool { return gexEnded(gexCommand(t, s, id)) }, end)
	f.release[a] <- store.TaskVerified
	r := testenv.Receive(t, "Scheduler.Run to return", ch)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out.String())
	}
	if n := gatesCalled.Load(); n != 0 {
		t.Errorf("Gates was called %d times, want none: the run's Commands runs the gate commands", n)
	}
	if n := kw.runs.Load(); n != 1 {
		t.Errorf("Commands ran %d gate commands, want 1", n)
	}
	if c := gexCommand(t, s, id); c.State != store.CommandDone {
		t.Errorf("gate command = %+v, want done\n%s", c, out.String())
	}
	if n := gexRuns(t, counter); n != 1 {
		t.Errorf("the gate command's check ran %d times, want once", n)
	}
}

func TestSchedulerGateExecutorStopsBeforeRunReturns(t *testing.T) {
	t.Parallel()
	s, _, f, p, out := gexSetup(t)
	started := filepath.Join(t.TempDir(), "started")
	// The check runs until the run is cancelled.
	id := gexQueue(t, p, "touch "+testenv.Quote(started)+" && sleep 3600")
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep, Gates: pipelineGates(p)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, end := swsRunAll(ctx, sch, RunOptions{PollInterval: time.Millisecond})
	f.waitStartUntil(t, end)
	testenv.EventuallyUntil(t, "the gate command's check to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, end)
	cancel()
	r := testenv.Receive(t, "Scheduler.Run to return", ch)
	if r.err != nil {
		t.Fatalf("Run: %v\n%s", r.err, out.String())
	}
	// The executor ended the interrupted command (queued it again or failed it) before Run
	// returned, and gave back its gate slot.
	if c := gexCommand(t, s, id); c.State == store.CommandRunning {
		t.Errorf("gate command is still running after Run returned: %+v\n%s", c, out.String())
	}
	release, ok, err := s.TryGateSlot(context.Background(), store.GateHolder{TaskID: "probe", PID: os.Getpid()}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatalf("the only gate slot is still held after Run returned")
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulerGateExecutorDepsErrorEndsRun(t *testing.T) {
	t.Parallel()
	s, _, f, _, out := gexSetup(t)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Out: out, Sleep: pollSleep,
		Gates: func() (gatecmd.Deps, error) { return gatecmd.Deps{}, fmt.Errorf("no host") }}
	_, err := sch.Run(context.Background(), RunOptions{PollInterval: time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "no host") {
		t.Fatalf("Run = %v, want the error of Gates", err)
	}
	if n := len(f.started); n != 0 {
		t.Errorf("%d tasks started, want none", n)
	}
}
