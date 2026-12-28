package scheduler

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// flakyRetryBlock leaves task id blocked by a flaky gate.
func flakyRetryBlock(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, id, store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", id, store.GateFlakyBlockedData{Attempt: 1, Goals: []string{"g9"}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, store.PhaseGate, "flaky test TestX"); err != nil {
		t.Fatal(err)
	}
}

// flakyRetryRun retries task id, with --retry-blocked or as `mill task retry` does, and runs.
func flakyRetryRun(t *testing.T, s *store.Store, f *fake, id string, retryBlocked bool, o Options) string {
	t.Helper()
	if !retryBlocked {
		if err := s.RetryTask(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	o.RetryBlocked = retryBlocked
	out := &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: out}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Options: o}))
	return out.String()
}

func TestFlakyRetryIsBroughtUpToDateHoweverItWasRetried(t *testing.T) {
	t.Parallel()
	for name, retryBlocked := range map[string]bool{"task retry": false, "retry-blocked": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"}, task{id: "b"})
			a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
			baseCheckBlockOnBase(t, s, a) // an earlier block on its starting point
			flakyRetryBlock(t, s, a)
			f := newFake(s)
			up, base := &baseCheckRecorder{}, &baseCheckRecorder{}
			out := flakyRetryRun(t, s, f, a, retryBlocked, Options{BringUpToDate: up.check, BaseCheck: base.check})
			if got := up.called(); len(got) != 1 || got[0] != a {
				t.Errorf("BringUpToDate calls = %v, want [%s]", got, a)
			}
			if got := base.called(); len(got) != 0 {
				t.Errorf("BaseCheck calls = %v, want none", got)
			}
			for _, id := range []string{a, b} {
				if tk := status(t, s, id); tk.Status != store.TaskVerified {
					t.Errorf("%s = %s (%s), want verified\n%s", id, tk.Status, tk.Reason, out)
				}
			}
		})
	}
}

func TestFlakyRetryThatCannotBeMovedStaysBlockedUntilTheNextRetry(t *testing.T) {
	t.Parallel()
	for name, retryBlocked := range map[string]bool{"task retry": false, "retry-blocked": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"})
			a := store.TaskID(g, "a")
			flakyRetryBlock(t, s, a)
			f := newFake(s)
			for _, tc := range []struct {
				up   *baseCheckRecorder
				want string
			}{
				{&baseCheckRecorder{reason: "it conflicts"}, "it conflicts"},
				{&baseCheckRecorder{err: errors.New("no remote")}, "bringing the task up to date before the retry failed: no remote"},
			} {
				flakyRetryRun(t, s, f, a, retryBlocked, Options{BringUpToDate: tc.up.check})
				if tk := status(t, s, a); tk.Status != store.TaskBlocked || tk.Phase != store.PhaseGate || tk.Reason != tc.want {
					t.Errorf("a = %s in %q (%s), want blocked in gate: %s", tk.Status, tk.Phase, tk.Reason, tc.want)
				}
				if got := tc.up.called(); len(got) != 1 {
					t.Errorf("BringUpToDate calls = %v, want one", got)
				}
			}
			if f.index("start "+a) >= 0 {
				t.Errorf("%s started", a)
			}
			if claims, err := s.ClaimedTasks(context.Background()); err != nil || len(claims) != 0 {
				t.Errorf("claims left = %v, %v", claims, err)
			}
			flakyRetryRun(t, s, f, a, retryBlocked, Options{BringUpToDate: (&baseCheckRecorder{}).check})
			if tk := status(t, s, a); tk.Status != store.TaskVerified {
				t.Errorf("a = %s (%s), want verified", tk.Status, tk.Reason)
			}
		})
	}
}

func TestFlakyRetryWithoutBringUpToDateStarts(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	flakyRetryBlock(t, s, a)
	flakyRetryRun(t, s, newFake(s), a, true, Options{})
	if tk := status(t, s, a); tk.Status != store.TaskVerified {
		t.Errorf("a = %s (%s), want verified", tk.Status, tk.Reason)
	}
}

func TestFlakyRetryWaitingForABusyTaskIsMovedOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	g := addGoal(t, s, task{id: "a"})
	a := store.TaskID(g, "a")
	flakyRetryBlock(t, s, a)
	if err := s.RetryTask(ctx, a); err != nil {
		t.Fatal(err)
	}
	other := store.Claimer{Owner: "other", PID: 1, Command: "task retry"}
	mine := store.Claimer{Owner: "mine", PID: 2, Command: "run"}
	if err := s.ClaimTasks(ctx, other, []string{a}); err != nil {
		t.Fatal(err)
	}
	up := &baseCheckRecorder{}
	move := func(ctx context.Context, tk store.Task) (string, error) {
		// Somebody else takes the task as soon as the move lets go of it.
		if err := s.ReleaseClaims(ctx, mine, []string{a}); err != nil {
			return "", err
		}
		if err := s.ClaimTasks(ctx, other, []string{a}); err != nil {
			return "", err
		}
		return up.check(ctx, tk)
	}
	f, p, out := newFake(s), newPoller(), &syncBuf{}
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: p.sleep, Out: out, Claimer: mine}
	ch, ended := swsRunAll(ctx, sch, RunOptions{Options: Options{BringUpToDate: move}})
	p.poke(t, ended)
	p.poke(t, ended)
	if got := up.called(); len(got) != 0 {
		t.Fatalf("BringUpToDate calls = %v while the task is busy, want none", got)
	}
	if err := s.ReleaseClaims(ctx, other, []string{a}); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		p.poke(t, ended)
	}
	if got := up.called(); len(got) != 1 {
		t.Fatalf("BringUpToDate calls = %v, want one\n%s", got, out)
	}
	f.noStart(t)
	if n := strings.Count(out.String(), a+": busy"); n != 1 {
		t.Errorf("busy logged %d times, want once:\n%s", n, out)
	}
	if err := s.ReleaseClaims(ctx, other, []string{a}); err != nil {
		t.Fatal(err)
	}
	if got := p.pokeUntilStart(t, f, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	for done := false; !done; {
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatal(r.err)
			}
			done = true
		case p.tick <- struct{}{}:
		}
	}
	if got := up.called(); len(got) != 1 {
		t.Errorf("BringUpToDate calls = %v, want one", got)
	}
}
