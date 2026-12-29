package cli

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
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
	keepRoot := keepRepo(t, "true")
	runRoot, _ := rwRepo(t, "")
	for _, tc := range []struct {
		root string
		args []string
	}{
		{keepRoot, []string{"keep", "g1", "--watch", "--interval", "10s"}},
		{runRoot, []string{"run", "g2"}},
	} {
		t.Run(tc.args[0], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waited := false
			wait := func(context.Context, time.Duration) bool {
				waited = true
				if w := waWatch(t, tc.root, tc.args[1]); w.Command != tc.args[0] || !slices.Contains(w.Actions, "restacked 1") {
					t.Errorf("watch = %+v, want one of %s with the action \"restacked 1\"", w, tc.args[0])
				}
				cancel()
				return false
			}
			if r := cwrRun(t, ctx, tc.root, wait, cwrNewClock().now, tc.args...); !waited {
				t.Errorf("no pass ended: %+v", r)
			}
		})
	}
}

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestKeepActionsOfThePassOverEveryGoalAddUpItsGoals(t *testing.T) {
	root, _ := waSetupTwoGoals(t)
	orig := keeperPassFn
	failAll := false
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if failAll {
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
	for _, tc := range []struct {
		args  []string
		waits int // mill run records its merge checks, of which only the first is due here
	}{{[]string{"keep", "--watch", "--interval", "10s"}, 2}, {[]string{"run"}, 1}} {
		args := tc.args
		t.Run(args[0], func(t *testing.T) {
			failAll = false
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waits := 0
			wait := func(context.Context, time.Duration) bool {
				waits++
				all := tkfEndedPass(t, root, args[0], "", waits < 2).Actions
				if waits == 2 { // no goal's pass succeeded
					if slices.Contains(all, "checked merges") {
						t.Errorf("actions of a pass that failed for every goal = %q, want no \"checked merges\"", all)
					}
					cancel()
					return false
				}
				want := []string{"checked merges", "restacked 3", "resolved 4", "fixed 1", "re-published 2", "re-ran CI 2", "combined check passed"}
				if !slices.Equal(all, want) {
					t.Errorf("actions of the watch of every goal = %q, want %q", all, want)
				}
				if g2 := tkfEndedPass(t, root, args[0], "g2", true).Actions; !slices.Contains(g2, "restacked 1") || !slices.Contains(g2, "re-ran CI 1") {
					t.Errorf("actions of g2's watch = %q, want its own counts", g2)
				}
				if waits == tc.waits {
					cancel()
					return false
				}
				failAll = true
				return true
			}
			if r := cwrRun(t, ctx, root, wait, cwrNewClock().now, args...); waits != tc.waits {
				t.Errorf("waits = %d, want %d: %+v", waits, tc.waits, r)
			}
		})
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
	root, _, h := ciE2ESetup(t)
	ciE2EStatus(t, h, "failure", hook.StatusCheck{Name: "unit", State: "failure", Summary: "FAIL TestA"})
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if got := ciE2EColumn(t, root); got != "failure" {
		t.Fatalf("review CI after the sync = %q, want failure", got)
	}
	commitOnMain(t, root, "other.txt", "other\n")
	gitC(t, root, "push", "-q", "origin", "main")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waited := false
	wait := func(context.Context, time.Duration) bool {
		waited = true
		got := cwrOnly(t, root).Actions
		for _, want := range []string{"restacked 1", "re-published 1", "re-ran CI 1"} {
			if !slices.Contains(got, want) {
				t.Errorf("actions = %q, want %q", got, want)
			}
		}
		cancel()
		return false
	}
	if r := cwrRun(t, ctx, root, wait, time.Now, "keep", "g1", "--watch", "--interval", "10s"); !waited {
		t.Errorf("no pass ended: %+v", r)
	}
}
