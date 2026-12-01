package scheduler

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// sldFixture is a goal where task b depends on task a, and a temporary repository in which
// both have a branch, b's starting at a's head. b is blocked, so --retry-blocked checks it.
type sldFixture struct {
	s       *store.Store
	r       *repo
	g, a, b string
}

func sldNew(t *testing.T, aStatus string) sldFixture {
	t.Helper()
	s, g := newGoal(t, task{id: "a"}, task{id: "b", deps: []string{"a"}})
	f := sldFixture{s: s, r: newRepo(t), g: g, a: store.TaskID(g, "a"), b: store.TaskID(g, "b")}
	f.r.branch(s, f.a, "mill/a", f.r.git("rev-parse", "main"))
	f.r.branch(s, f.b, "mill/b", f.r.git("rev-parse", "mill/a"))
	setStatuses(t, s, aStatus, f.a)
	setStatuses(t, s, store.TaskBlocked, f.b)
	return f
}

// sldLand moves ref to a new commit on top of mill/a, as if a had landed and the base had
// moved on, leaving the local main where it was unless ref names it.
func (f sldFixture) sldLand(ref string) {
	f.r.t.Helper()
	f.r.git("branch", "landing", "mill/a")
	f.r.git("update-ref", ref, f.r.commit("landing", "landed.txt"))
	f.r.git("checkout", "-q", "main")
	f.r.git("branch", "-q", "-D", "landing")
}

// sldRetry runs the goal with --retry-blocked and returns the result and the tasks
// Reprepare was called for.
func (f sldFixture) sldRetry(t *testing.T, remote string) (Result, []string) {
	t.Helper()
	rc := &recorder{}
	sch := &Scheduler{Store: f.s, MaxParallel: 2, RunTask: newFake(f.s).run,
		Sleep: func(ctx context.Context, _ time.Duration) error { return pollSleep(ctx, time.Millisecond) }}
	res, err := sch.RunGoal(context.Background(), f.g, Options{RetryBlocked: true, Reprepare: rc.reprepare,
		RepoDir: f.r.dir, BaseBranch: "main", Remote: remote})
	if err != nil {
		t.Fatal(err)
	}
	return res, rc.called()
}

func TestRetryBlockedLandedDepWithoutBranchCountsAsBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		remote    string // Options.Remote
		addRemote bool   // whether the repository has that remote
		landOn    string // the ref the landing moves
		rebased   bool
	}{
		{name: "remote base has moved", remote: "origin", addRemote: true, landOn: "refs/remotes/origin/main", rebased: true},
		{name: "only the local base has moved, with a remote", remote: "origin", addRemote: true, landOn: "refs/heads/main"},
		{name: "local base has moved, no remote configured", landOn: "refs/heads/main", rebased: true},
		{name: "local base has moved, remote not in the repository", remote: "origin", landOn: "refs/heads/main", rebased: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := sldNew(t, store.TaskLanded)
			if tc.addRemote {
				f.r.git("remote", "add", "origin", t.TempDir())
				f.r.git("update-ref", "refs/remotes/origin/main", "main")
			}
			f.sldLand(tc.landOn)
			f.r.git("branch", "-q", "-D", "mill/a")

			res, called := f.sldRetry(t, tc.remote)
			if res.Status != store.GoalDone {
				t.Fatalf("retry run = %+v, %s is %q", res, f.b, status(t, f.s, f.b).Reason)
			}
			var want []string
			if tc.rebased {
				want = []string{f.b}
			}
			if !slices.Equal(called, want) {
				t.Errorf("Reprepare called for %v, want %v", called, want)
			}
		})
	}
}

func TestRetryBlockedLandedDepRemoteWithoutBaseBlocksTask(t *testing.T) {
	t.Parallel()
	f := sldNew(t, store.TaskLanded)
	f.r.git("remote", "add", "origin", t.TempDir())

	res, _ := f.sldRetry(t, "origin")
	tk := status(t, f.s, f.b)
	if res.Status != store.GoalBlocked || tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, `base branch "refs/remotes/origin/main"`) {
		t.Errorf("run = %+v, %s = %s (%s), want blocked naming the missing remote base", res, f.b, tk.Status, tk.Reason)
	}
}

func TestRetryBlockedVerifiedNotLandedDepWithoutBranchBlocksTask(t *testing.T) {
	t.Parallel()
	f := sldNew(t, store.TaskVerified)
	f.r.git("branch", "-q", "-D", "mill/a")

	res, called := f.sldRetry(t, "")
	tk := status(t, f.s, f.b)
	if res.Status != store.GoalBlocked || tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, `dependency branch "mill/a"`) {
		t.Errorf("run = %+v, %s = %s (%s), want blocked with the dependency branch error", res, f.b, tk.Status, tk.Reason)
	}
	if len(called) != 0 {
		t.Errorf("Reprepare called for %v, want none", called)
	}
}
