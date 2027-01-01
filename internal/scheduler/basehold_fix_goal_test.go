package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

const bhfOwns = "internal/a/**"

// bhfGoals makes an ordinary goal and an approved flaky-fix goal of one task each, both
// owning bhfOwns, and returns the store and the two task ids.
func bhfGoals(t *testing.T) (s *store.Store, ordinary, fix string) {
	t.Helper()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a", owns: []string{bhfOwns}})
	ordinary = store.TaskID(g, "a")
	spec := fgfSpec("fix")
	spec.Owns = []string{bhfOwns}
	pl := plan.Plan{Goal: "fix", Assumptions: []string{}, Tasks: []taskspec.Spec{spec}}
	_, b, err := s.ProposeFlakyFix(ctx, ordinary, []store.FlakyName{{Kind: store.FlakyTest, Name: "TestA"}},
		func([]store.FlakyName) (string, json.RawMessage, error) {
			raw, err := json.Marshal(pl)
			return pl.Goal, raw, err
		})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, b, pl); err != nil {
		t.Fatal(err)
	}
	return s, ordinary, store.TaskID(b, "fix")
}

func TestBaseHoldFixGoalStartsWhileOrdinaryTaskWithSameOwnsIsHeld(t *testing.T) {
	t.Parallel()
	for name, baseReach := range map[string]func(context.Context, string, []string) (reach.Result, error){
		// Without BaseReach and ci_reach_cmd the reach of code owns is Unknown.
		"unknown reach":               nil,
		"reaches the failing package": newDirReach().reach,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			root := t.TempDir()
			s, ordinary, fix := bhfGoals(t)
			recordBase(t, s, root, redBase(baseHead, namedCheck(store.BaseCITest{Pkg: "example.com/m/internal/a", Name: "TestA"})))
			f := newFake(s)
			out := &syncBuf{}
			sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Out: out, Sleep: pollSleep}
			ch, ended := swsRunAllAsync(ctx, sch, RunOptions{PollInterval: time.Millisecond,
				Options: Options{RepoDir: root, BaseReach: baseReach}})

			if got := f.waitStartUntil(t, ended); got != fix {
				t.Fatalf("first start = %s, want the fix goal's task %s\n%s", got, fix, out)
			}
			want := "base branch red: master at 1111111 fails example.com/m/internal/a TestA; starts when it is green"
			waitFor := func() bool {
				return status(t, s, fix).Status == store.TaskVerified && waitReasonOf(t, s, ordinary) == want
			}
			testenv.EventuallyUntil(t, "fix verified and the ordinary task held", waitFor, ended)
			cancel()
			waitUnreachRun(t, ch, out)
			if got := status(t, s, ordinary).Status; got != store.TaskPending {
				t.Errorf("ordinary task = %s, want pending: it never started", got)
			}
		})
	}
}

func TestBaseHoldFixGoalIsDecidedOncePerHead(t *testing.T) {
	t.Parallel()
	s, _, fix := bhfGoals(t)
	out := &syncBuf{}
	sch := &Scheduler{Store: s, Out: out}
	st := &runState{}
	base := redBase(baseHead, store.BaseCICheck{Name: "lint"})
	tk := status(t, s, fix)
	if got := sch.baseHeldReason(context.Background(), st, &base, tk); got != "" {
		t.Fatalf("wait reason = %q, want none", got)
	}
	// A second read of the closed store would fail and hold the task.
	s.Close()
	if got := sch.baseHeldReason(context.Background(), st, &base, tk); got != "" {
		t.Errorf("wait reason at the same head = %q, want none\n%s", got, out)
	}
}

func TestBaseHoldFixGoalLookupFailureDecidesByReach(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		pkg  string
		held bool
	}{
		"reaches the failing package": {"example.com/m/internal/a", true},
		"reaches another package":     {"example.com/m/internal/b", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, _, fix := bhfGoals(t)
			tk := status(t, s, fix)
			// Every read of a closed store fails.
			s.Close()
			out := &syncBuf{}
			sch := &Scheduler{Store: s, Out: out}
			st := &runState{o: RunOptions{Options: Options{BaseReach: func(context.Context, string, []string) (reach.Result, error) {
				return reach.Result{Packages: []string{tc.pkg}}, nil
			}}}}
			base := redBase(baseHead, namedCheck(store.BaseCITest{Pkg: "example.com/m/internal/a", Name: "TestA"}))
			got := sch.baseHeldReason(context.Background(), st, &base, tk)
			if held := strings.HasPrefix(got, store.BaseRedWaitPrefix); held != tc.held {
				t.Errorf("wait reason = %q, want held %t", got, tc.held)
			}
			if want := fix + ": cannot tell whether its goal is a flaky-fix goal"; !strings.Contains(out.String(), want) {
				t.Errorf("log = %q, want it to contain %q", out, want)
			}
		})
	}
}
