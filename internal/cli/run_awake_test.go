package cli

import (
	"bytes"
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/awake"
	"github.com/msidorkevich/mill/internal/testenv"
)

// fakeCaffeinate is a started fake caffeinate; it runs until stopped.
type fakeCaffeinate struct {
	mu      sync.Mutex
	stopped bool
}

func (p *fakeCaffeinate) Exited() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.stopped
}

func (p *fakeCaffeinate) Stop() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stopped = true
	return nil
}

// fakeAwakeStarter is an Env.AwakeStart that records every caffeinate it starts.
type fakeAwakeStarter struct {
	mu    sync.Mutex
	procs []*fakeCaffeinate
	args  [][]string
}

func (s *fakeAwakeStarter) start(path string, args ...string) (awake.Process, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := &fakeCaffeinate{}
	s.procs = append(s.procs, p)
	s.args = append(s.args, args)
	return p, nil
}

// counts returns how many fake caffeinates were started and how many still run.
func (s *fakeAwakeStarter) counts() (started, running int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.procs {
		if !p.Exited() {
			running++
		}
	}
	return len(s.procs), running
}

// awRun runs `mill run` with the fake caffeinate starter, watching enabled and keep wait wait.
func awRun(ctx context.Context, root string, st *fakeAwakeStarter, wait func(context.Context, time.Duration) bool, args ...string) result {
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, RunWatch: true, AwakeStart: st.start}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

func TestRunAwakeHeldWhileTaskRunsAndStoppedOnExit(t *testing.T) {
	t.Parallel()
	root, _ := rwRepo(t, "")
	st := &fakeAwakeStarter{}
	r := awRun(context.Background(), root, st, nil, "run", "g2", "--no-watch")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	started, running := st.counts()
	if started == 0 {
		t.Fatalf("no caffeinate was started while g2/a ran\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
	}
	if running != 0 {
		t.Fatalf("%d of %d caffeinates still run after mill run exited", running, started)
	}
	if want := []string{"-i", "-w"}; !reflect.DeepEqual(st.args[0][:2], want) {
		t.Errorf("caffeinate args = %q, want %q and the pid", st.args[0], want)
	}
}

func TestRunAwakeKeeperPassAcquiresAndReleases(t *testing.T) {
	t.Parallel()
	root, _ := rwRepo(t, "")
	// g2 is published: the watching run below starts no task, only keeper passes run.
	if r := awRun(context.Background(), root, &fakeAwakeStarter{}, nil, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("first run: %+v", r)
	}
	st := &fakeAwakeStarter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			// A keeper pass ran before the first wait: it held the assertion, and with nothing
			// in flight it is released.
			testenv.Eventually(t, "a keeper pass to acquire and release the assertion", func() bool {
				started, running := st.counts()
				return started > 0 && running == 0
			})
		}
		if waits == 2 {
			cancel()
		}
		return rwSleep(ctx)
	}
	r := awRun(ctx, root, st, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if waits < 2 {
		t.Fatalf("keep waits = %d, want 2 (the second cancels)", waits)
	}
	if started, running := st.counts(); started == 0 || running != 0 {
		t.Fatalf("after a cancelled run: %d caffeinates started, %d running; want some started, none running", started, running)
	}
}

func TestRunAwakeClosedOnSignalWhileTaskHeld(t *testing.T) {
	t.Parallel()
	root, _, g := mtRepo(t)
	s := openTestStore(t, root)
	st := &fakeAwakeStarter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: true, AwakeStart: st.start}
	go func() { r.done <- Run(ctx, env, []string{"run", "g1"}) }()
	t.Cleanup(func() { g.release(t, "all") })

	waitHeld(t, s, r, "g1/q")
	if _, running := st.counts(); running != 1 {
		t.Fatalf("caffeinates running while g1/q is in its gate = %d, want 1", running)
	}
	// A signal ends the run's context while q's gate still holds the assertion.
	cancel()
	g.release(t, "all")
	r.finish(t)
	if started, running := st.counts(); running != 0 {
		t.Fatalf("%d of %d caffeinates still run after mill run exited on a signal", running, started)
	}
}
