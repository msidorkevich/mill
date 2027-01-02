package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// runCIPollEnv is a published repository (keepRepo's g2/a and g2/b with the scripted status
// hook) and the env of a run polling its CI: a stepped CI poll wait and a clock it advances.
type runCIPollEnv struct {
	root string
	hook *ciPollHook
	s    *store.Store
	env  Env

	mu       sync.Mutex
	now      time.Time
	interval time.Duration // the live merge_check_interval
	cfg      config.Config

	waits chan time.Duration // each wait of the CI poll, sent once its round ended
	next  chan bool          // what the wait returns
}

func runCIPollSetup(t *testing.T) *runCIPollEnv {
	t.Helper()
	root, h := ciPollPublished(t, "1m")
	cfg, err := config.Load(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	e := &runCIPollEnv{root: root, hook: h, s: openTestStore(t, root), cfg: cfg, now: time.Now(), interval: time.Hour,
		waits: make(chan time.Duration), next: make(chan bool)}
	e.env = Env{Stdout: &syncBuffer{}, Stderr: &syncBuffer{}, Dir: root, Now: e.clock,
		CIPollWait: func(ctx context.Context, d time.Duration) bool {
			select {
			case e.waits <- d:
			case <-ctx.Done():
				return false
			}
			select {
			case ok := <-e.next:
				e.mu.Lock()
				e.now = e.now.Add(d)
				e.mu.Unlock()
				return ok
			case <-ctx.Done():
				return false
			}
		}}
	e.env.liveConfig = func() config.Config {
		e.mu.Lock()
		defer e.mu.Unlock()
		c := e.cfg
		c.MergeCheckInterval.Duration = e.interval
		return c
	}
	return e
}

func (e *runCIPollEnv) clock() time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.now
}

func (e *runCIPollEnv) setInterval(d time.Duration) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.interval = d
}

// start starts the CI poll of the run; the returned channel is closed once its stop returned
// after ctx ended.
func (e *runCIPollEnv) start(t *testing.T, ctx context.Context, claimer store.Claimer) <-chan struct{} {
	t.Helper()
	stop := startCIPoll(ctx, e.env, e.s, e.cfg, project.PathsAt(e.root), claimer)
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		stop()
		close(stopped)
	}()
	return stopped
}

// runCIPollMarkedReady counts the marked-ready events of taskID.
func runCIPollMarkedReady(t *testing.T, s *store.Store, taskID string) int {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == keeper.MarkedReadyEvent {
			n++
		}
	}
	return n
}

// runCIPollGreenCombined records a green combined check of every task of g1 and g2 that has a
// branch, at its current head on the current remote base tip.
func runCIPollGreenCombined(t *testing.T, e *runCIPollEnv) {
	t.Helper()
	ctx := context.Background()
	base, err := gitx.RevParse(ctx, e.root, "refs/remotes/origin/main")
	if err != nil {
		t.Fatal(err)
	}
	heads := map[string]string{}
	for _, g := range []string{"g1", "g2"} {
		tasks, err := e.s.GoalTasks(ctx, g)
		if err != nil {
			t.Fatal(err)
		}
		for _, tk := range tasks {
			br, err := e.s.GetBranch(ctx, tk.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			heads[tk.ID] = br.HeadSHA
		}
	}
	if _, err := e.s.AppendEvent(ctx, "combined-checked", "", "", map[string]any{
		"fingerprint": "earlier", "base": base, "heads": heads, "result": "green"}); err != nil {
		t.Fatal(err)
	}
}

func TestRunCIPollMarksGreenPRReadyWhileCombinedCheckIsBlocked(t *testing.T) {
	t.Parallel()
	e := runCIPollSetup(t)
	e.hook.ciPollScript(t, "g2/a", "pending", "")
	e.hook.ciPollScript(t, "g2/b", "pending", "")

	// The combined check's check_cmd marks that it started, then waits on a barrier file.
	bar, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	groups := testenv.NewGroups(t)
	started := filepath.Join(bar, "started")
	e.cfg.CheckCmd = ": > " + testenv.Quote(started) + "; { " +
		groups.Script(testenv.WaitForFileUntilGoneScript(bar, "release")) + "; } || exit 1"
	release := func() {
		if err := os.WriteFile(filepath.Join(bar, "release"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// g1's verified tasks and g2/b are the combined check's branches. g2/a is busy with another
	// step (a fixer, say) when the check claims its branches, so the check leaves it out; that
	// step ends while the check runs.
	if r := run(t, e.root, nil, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	other := store.NewClaimer("fixer")
	if err := e.s.ClaimTasks(ctx, other, []string{"g2/a"}); err != nil {
		t.Fatal(err)
	}

	// The merge tick's keeper pass, over the same store, runs into its combined check and
	// blocks there on the barrier.
	paths := project.PathsAt(e.root)
	step := &runKeeperStep{env: e.env, s: e.s, cfg: e.cfg, paths: paths, claimer: store.NewClaimer("run-sync")}
	if err := step.start(scheduler.NewAgentSlots(e.cfg.MaxParallel), agentcmd.NewDesk()); err != nil {
		t.Fatal(err)
	}
	// The combined check's probe is a queued gate command, run as `mill run` runs it.
	chRunGateQueue(t, ctx, e.s, e.cfg, paths)
	passEnded := make(chan struct{})
	go func() {
		defer close(passEnded)
		step.checkPass(ctx)
	}()
	defer func() {
		release()
		testenv.Receive(t, "the keeper pass to end", passEnded)
	}()
	testenv.EventuallyUntil(t, "the combined check to block on its barrier", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, testenv.End{What: "the keeper pass returned", C: passEnded})
	if err := e.s.ReleaseClaims(ctx, other, []string{"g2/a"}); err != nil {
		t.Fatal(err)
	}
	e.hook.ciPollCalls(t) // what the pass queried before its combined check

	stopped := e.start(t, ctx, step.claimer)

	// The first round runs at once and finds CI pending.
	if d := testenv.Receive(t, "the first CI poll round to end", e.waits); d != time.Hour {
		t.Errorf("first wait = %s, want the live merge_check_interval 1h", d)
	}
	if calls := e.hook.ciPollCalls(t); !slices.Contains(calls, "g2/a") {
		t.Fatalf("first round queried %v, want g2/a", calls)
	}
	if n := runCIPollMarkedReady(t, e.s, "g2/a"); n != 0 {
		t.Fatalf("g2/a marked ready %d times while CI was pending", n)
	}

	// g2/a changes what g1's ready branches change: an earlier green combined check covers
	// them at their heads, so that only CI holds g2/a back.
	runCIPollGreenCombined(t, e)

	// CI turns green and the live interval changes: the next round waits the new interval.
	e.hook.ciPollScript(t, "g2/a", "success", "")
	e.setInterval(2 * time.Hour)
	e.next <- true
	if d := testenv.Receive(t, "the second CI poll round to end", e.waits); d != 2*time.Hour {
		t.Errorf("second wait = %s, want the changed live merge_check_interval 2h", d)
	}
	select {
	case <-passEnded:
		t.Fatal("the keeper pass ended before its combined check's barrier was released")
	default:
	}
	if n := ciPollEventCount(t, e.s, "g2/a"); n != 2 {
		t.Errorf("g2/a has %d CI events, want pending and success recorded", n)
	}
	if st, _ := statusOf(t, e.s, "g2/a"); st != store.TaskMergeable {
		t.Errorf("g2/a = %s after CI turned green, want %s", st, store.TaskMergeable)
	}
	if n := runCIPollMarkedReady(t, e.s, "g2/a"); n != 1 {
		t.Fatalf("g2/a marked ready %d times while the combined check is blocked, want 1\nstdout: %s\nstderr: %s",
			n, e.env.Stdout, e.env.Stderr)
	}

	// The run ends while the poll waits: the loop ends and stop returns.
	cancel()
	testenv.Receive(t, "the CI poll to stop with the run", stopped)
}

func TestRunCIPollSkipsRoundsWhileUnreachableHoldIsSet(t *testing.T) {
	t.Parallel()
	e := runCIPollSetup(t)
	e.hook.ciPollScript(t, "g2/a", "success", "")
	e.hook.ciPollScript(t, "g2/b", "success", "")
	e.hook.ciPollCalls(t)
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	if err := e.s.SetRunHold(ctx, e.root, store.RunHold{Kind: store.RunHoldUnreachable, What: "api.example.test unreachable",
		Since: e.clock(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	stopped := e.start(t, ctx, store.NewClaimer("run-sync"))

	for i := range 2 {
		testenv.Receive(t, "a CI poll round to end while held", e.waits)
		if calls := e.hook.ciPollCalls(t); len(calls) != 0 {
			t.Fatalf("round %d queried %v while the unreachable hold is set, want nothing", i+1, calls)
		}
		if n := runCIPollMarkedReady(t, e.s, "g2/a"); n != 0 {
			t.Fatalf("round %d marked g2/a ready while the unreachable hold is set", i+1)
		}
		e.next <- true
	}

	if err := e.s.ClearRunHold(ctx, e.root); err != nil {
		t.Fatal(err)
	}
	testenv.Receive(t, "a CI poll round to end while held", e.waits)
	// That round may have read the hold before it was cleared: the next one polls.
	e.next <- true
	testenv.Receive(t, "a CI poll round to end after the hold cleared", e.waits)
	if calls := e.hook.ciPollCalls(t); !slices.Contains(calls, "g2/a") {
		t.Fatalf("rounds after the hold cleared queried %v, want g2/a", calls)
	}
	if n := runCIPollMarkedReady(t, e.s, "g2/a"); n != 1 {
		t.Fatalf("g2/a marked ready %d times after the hold cleared, want 1\nstderr: %s", n, e.env.Stderr)
	}

	cancel()
	testenv.Receive(t, "the CI poll to stop with the run", stopped)
}
