package cli

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestKeepActionsNameWhatThePassDid(t *testing.T) {
	t.Parallel()
	repub := func(id, sha string) []syncer.Republished { return []syncer.Republished{{TaskID: id, SHA: sha}} }
	failed := []cistatus.Change{{TaskID: "g1/a", SHA: "old", State: "failure", Previous: "pending"}}
	reran := []string{"g1/a"}
	for name, tc := range map[string]struct {
		r    keeper.Result
		want []string
	}{
		"only checked": {keeper.Result{}, []string{"checked merges"}},
		"only restacked by the sync": {keeper.Result{Sync: syncer.Result{Restacked: []syncer.Restacked{{TaskID: "g1/a"}}}},
			[]string{"checked merges", "restacked 1"}},
		"restacked by the sync and the keeper": {keeper.Result{Sync: syncer.Result{Restacked: []syncer.Restacked{{TaskID: "g1/a"}}},
			Rebased: []keeper.Rebased{{TaskID: "g1/b"}, {TaskID: "g1/c"}}}, []string{"checked merges", "restacked 3"}},
		"re-published by the sync and the keeper": {keeper.Result{Sync: syncer.Result{Republished: repub("g1/a", "1")}, Republished: repub("g1/b", "2")},
			[]string{"checked merges", "re-published 2"}},
		"published from the queue": {keeper.Result{Queue: keeper.Queue{Published: []keeper.QueuePublished{{TaskID: "g1/a"}}}},
			[]string{"checked merges", "published 1"}},
		"only re-ran CI after a failure": {keeper.Result{CI: failed, Republished: repub("g1/a", "new"), CIReruns: reran},
			[]string{"checked merges", "polled CI", "re-published 1", "re-ran CI 1"}},
		"re-ran CI after a failure recorded before the pass": {keeper.Result{Republished: repub("g1/a", "new"), CIReruns: reran},
			[]string{"checked merges", "re-published 1", "re-ran CI 1"}},
		"CI failed and nothing was re-published": {keeper.Result{CI: failed}, []string{"checked merges", "polled CI"}},
		"the fixer fixed the CI failure": {keeper.Result{CI: failed, Fixed: []string{"g1/a"}, Republished: repub("g1/a", "new")},
			[]string{"checked merges", "polled CI", "fixed 1", "re-published 1"}},
		"resolved": {keeper.Result{Rebased: []keeper.Rebased{{TaskID: "g1/a"}, {TaskID: "g1/b"}}, ResolvedRerere: []string{"g1/a"}, ResolvedAgent: []string{"g1/b"}},
			[]string{"checked merges", "restacked 2", "resolved 2"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := keepActions(config.Config{}, &tc.r, nil); !slices.Equal(got, tc.want) {
				t.Errorf("actions = %q, want %q", got, tc.want)
			}
		})
	}
}

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestKeepActionsOfAPassThatOnlyRestackedAreRecorded(t *testing.T) {
	orig := keeperPassFn
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		r, err := orig(ctx, o)
		r.Sync.Restacked = append(r.Sync.Restacked, syncer.Restacked{TaskID: "g2/a"})
		return r, err
	}
	t.Cleanup(func() { keeperPassFn = orig })
	root, _ := rwRepo(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := false
	wait := func(context.Context, time.Duration) bool {
		waited = true
		if w := waWatch(t, root, "g2"); w.Command != "run" || !slices.Contains(w.Actions, "restacked 1") {
			t.Errorf("watch = %+v, want one of run with the action \"restacked 1\"", w)
		}
		cancel()
		return false
	}
	if r := cwrRun(t, ctx, root, wait, cwrNewClock().now, "run", "g2"); !waited {
		t.Errorf("no pass ended: %+v", r)
	}
}

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestKeepActionsOfThePassOverEveryGoalAddUpItsGoals(t *testing.T) {
	root, _ := waSetupTwoGoals(t)
	orig := keeperPassFn
	var failAll atomic.Bool
	release := make(chan struct{}) // closed once the second merge check is recorded
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if failAll.Load() {
			// The failed pass ends only after the test read the record of the check that started it.
			select {
			case <-release:
			case <-ctx.Done():
			}
			return keeper.Result{}, errors.New("tkf injected failure")
		}
		r, err := orig(ctx, o)
		a, b := o.Goal+"/a", o.Goal+"/b"
		r.Sync.Restacked = append(r.Sync.Restacked, syncer.Restacked{TaskID: a})
		r.ResolvedRerere = append(r.ResolvedRerere, a)
		r.ResolvedAgent = append(r.ResolvedAgent, b)
		r.Republished = append(r.Republished, syncer.Republished{TaskID: a})
		r.CIReruns = append(r.CIReruns, a)
		if o.Goal == "g3" {
			r.Rebased = append(r.Rebased, keeper.Rebased{TaskID: b})
			r.Fixed = append(r.Fixed, b)
		}
		return r, err
	}
	t.Cleanup(func() { keeperPassFn = orig })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// The merge timer checks a second time only once the test allows it (second), and then
	// tells the test that it recorded that check (checked).
	second, checked := make(chan struct{}), make(chan struct{})
	var checks atomic.Int32
	merge := func(ctx context.Context, _ time.Duration) bool {
		switch checks.Add(1) {
		case 1:
			select {
			case <-second:
				return true
			case <-ctx.Done():
				return false
			}
		case 2:
			close(checked)
		}
		<-ctx.Done()
		return false
	}
	waits := 0
	wait := func(context.Context, time.Duration) bool {
		waits++
		all := tkfEndedPass(t, root, "run", "", true).Actions
		want := []string{"checked merges", "restacked 3", "resolved 4", "fixed 1", "re-published 2", "re-ran CI 2", "combined check passed"}
		if !slices.Equal(all, want) {
			t.Errorf("actions of the watch of every goal = %q, want %q", all, want)
		}
		if g2 := tkfEndedPass(t, root, "run", "g2", true).Actions; !slices.Contains(g2, "restacked 1") || !slices.Contains(g2, "re-ran CI 1") {
			t.Errorf("actions of g2's watch = %q, want its own counts", g2)
		}
		// A later merge check starts a keeper pass that fails for every goal.
		failAll.Store(true)
		close(second)
		hang := testenv.HangContext(t)
		select {
		case <-checked:
		case <-hang.Done():
			t.Errorf("the merge timer did not check a second time")
			cancel()
			return false
		}
		before := tkfEndedPass(t, root, "run", "", false)
		close(release)
		var after store.KeeperWatch
		if !runwPoll(hang, func() bool {
			after = tkfEndedPass(t, root, "run", "", false)
			return after.PassEndedAt.After(before.PassEndedAt)
		}) {
			t.Errorf("the watch of every goal = %+v, want the pass of the second merge check recorded after %v", after, before.PassEndedAt)
		} else if slices.Contains(after.Actions, "checked merges") {
			t.Errorf("actions of a pass that failed for every goal = %q, want no \"checked merges\"", after.Actions)
		}
		cancel()
		return false
	}
	if r := ktwRunWatch(t, ctx, root, wait, merge, cwrNewClock().now, "run"); waits != 1 {
		t.Errorf("waits = %d, want 1: %+v", waits, r)
	}
}

// tkfEndedPass returns the running watch of command over goal ("" for every goal) in root once
// a pass of it ended: the merge timer of `mill run` records its pass while the run's loop waits.
// With checked, the pass must be a keeper pass that checked merges: the merge timer records its
// check ("merge check") before the keeper pass the check started, on a goroutine of its own,
// records what it did.
func tkfEndedPass(t *testing.T, root, command, goal string, checked bool) store.KeeperWatch {
	t.Helper()
	var ws []store.KeeperWatch
	ended := func(w store.KeeperWatch) bool {
		return w.Command == command && w.GoalID == goal && w.StoppedAt.IsZero() && !w.PassEndedAt.IsZero() &&
			(!checked || slices.Contains(w.Actions, "checked merges"))
	}
	// It runs in the keep wait, which may not be the test goroutine: it waits with
	// runwPoll, bounded only by the test binary's deadline, and reports with Errorf.
	if runwPoll(testenv.HangContext(t), func() bool {
		ws = cwrWatches(t, root)
		return slices.ContainsFunc(ws, ended)
	}) {
		for _, w := range ws {
			if ended(w) {
				return w
			}
		}
	}
	t.Errorf("keeper watches = %+v, want a running one of %s over goal %q with a finished pass", ws, command, goal)
	return store.KeeperWatch{}
}

func TestKeepActionsNameTheCIRerunOfAFailureAnEarlierSyncRecorded(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	h := ciPollConfigure(t, root, "1h")
	// The run's own keeper pass re-publishes the restacked child for its CI to check
	// (restack_gate = "ci") rather than queueing a local gate as keeper work.
	ktwPrependConfig(t, root, "restack_gate = \"ci\"\n")
	h.ciPollScript(t, "g2/a", "success", "")
	h.ciPollScript(t, "g2/b", "failure", "")
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	s := openTestStore(t, root)
	if n := ciPollEventCount(t, s, "g2/b"); n != 1 {
		t.Fatalf("g2/b has %d CI events after the sync, want its failure recorded", n)
	}
	// The parent lands: the run's pass restacks g2/b, whose CI the sync recorded red.
	h.ciPollScript(t, "g2/b", "pending", "")
	mergeReview(t, forge(t, bare), "g2/a")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	wait := func(context.Context, time.Duration) bool {
		waits++
		got := tkfEndedPass(t, root, "run", "g2", true).Actions
		for _, want := range []string{"restacked 1", "re-published 1", "re-ran CI 1"} {
			if !slices.Contains(got, want) {
				t.Errorf("actions of g2's watch = %q, want %q", got, want)
			}
		}
		cancel()
		return false
	}
	if r := ktwRunWatch(t, ctx, root, wait, nil, time.Now, "run", "g2"); waits != 1 {
		t.Errorf("waits = %d, want 1: %+v", waits, r)
	}
}

// The loop of `mill run` takes the pass of the merge timer's first check as its first pass: with
// that check held until the run recorded the start of its watch, the pass that restacks is the
// check's, the loop reads it, and no pass of the loop's own repeats it and records nothing done.
func TestRunTakesTheFirstMergeChecksPassAsItsFirstPass(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	h := ciPollConfigure(t, root, "1h")
	ktwPrependConfig(t, root, "restack_gate = \"ci\"\n")
	h.ciPollScript(t, "g2/a", "success", "")
	h.ciPollScript(t, "g2/b", "pending", "")
	mergeReview(t, forge(t, bare), "g2/a")
	var held sync.Mutex
	held.Lock()
	var unlockOnce sync.Once
	unlock := func() { unlockOnce.Do(held.Unlock) }
	defer unlock()
	// The check is let go once the run's watch of g2 is recorded, so the loop has reached its
	// first pass.
	hang := testenv.HangContext(t)
	s := openTestStore(t, root)
	go func() {
		defer unlock()
		runwPoll(hang, func() bool {
			ws, err := s.KeeperWatches(hang)
			if err != nil {
				t.Errorf("KeeperWatches: %v", err)
				return true
			}
			return slices.ContainsFunc(ws, func(w store.KeeperWatch) bool {
				return w.Command == "run" && w.GoalID == "g2" && w.StoppedAt.IsZero()
			})
		})
	}()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	var read store.KeeperWatch
	// The timer waits right after its check kicked the check's pass: that check has ended.
	checked := make(chan struct{})
	var checkedOnce sync.Once
	merge := func(ctx context.Context, d time.Duration) bool {
		checkedOnce.Do(func() { close(checked) })
		return ktwIdle(ctx, d)
	}
	wait := func(context.Context, time.Duration) bool {
		waits++
		select {
		case <-checked:
		default:
			t.Error("the loop's first pass ended before the merge timer's first check ended")
		}
		read = tkfEndedPass(t, root, "run", "g2", true)
		cancel()
		return false
	}
	var out, errb bytes.Buffer
	code := Run(ctx, Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, MergeWait: merge, CIPollWait: ktwIdle, Now: time.Now, RunWatch: true, mergeCheckLock: &held},
		[]string{"run", "g2"})
	if waits != 1 {
		t.Fatalf("waits = %d, want 1: code %d\nstdout: %s\nstderr: %s", waits, code, out.String(), errb.String())
	}
	if !slices.Contains(read.Actions, "restacked 1") {
		t.Errorf("actions of g2's watch at the loop's first wait = %q, want the first check's pass with \"restacked 1\"", read.Actions)
	}
	// The run ended only after every pass it started ended: a later pass, which would find
	// nothing left to do, would show here.
	var last store.KeeperWatch
	for _, w := range cwrWatches(t, root) {
		if w.Command == "run" && w.GoalID == "g2" {
			last = w
		}
	}
	if !slices.Equal(last.Actions, read.Actions) {
		t.Errorf("actions of g2's watch after the run = %q, want only the first check's pass %q", last.Actions, read.Actions)
	}
}
