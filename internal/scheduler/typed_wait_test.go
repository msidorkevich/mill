package scheduler

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// stwWait returns the wait stored for task id, the zero wait when there is none.
func stwWait(t *testing.T, s *store.Store, id string) store.Wait {
	t.Helper()
	if w := status(t, s, id).Wait; w != nil {
		return *w
	}
	return store.Wait{}
}

// stwAwait polls until the stored wait of task id is want and checks the text shown for it,
// failing at once when end, the run that writes it, has ended first.
func stwAwait(t *testing.T, s *store.Store, id string, want store.Wait, text string, end testenv.End) {
	t.Helper()
	testenv.EventuallyUntil(t, "the wait of "+id+" to be "+want.Key(), func() bool {
		return stwWait(t, s, id).Equal(want)
	}, end)
	if got := want.Text(); got != text {
		t.Errorf("text of the wait of %s = %q, want %q", id, got, text)
	}
}

// stwState returns a run state that recorded waits, which are stored too.
func stwState(t *testing.T, s *store.Store, o Options, waits map[string]store.Wait) *runState {
	t.Helper()
	for id, w := range waits {
		if err := s.SetWait(context.Background(), id, w); err != nil {
			t.Fatal(err)
		}
	}
	return &runState{o: RunOptions{Options: o}, waits: maps.Clone(waits)}
}

func TestSchedulerRecordsTypedWaitForSharedOwnsSlotAndInFlightLimit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		owns                  []string
		parallel, in, battery int
		want                  func(running string) store.Wait
		text                  func(running string) string
	}{
		"shared owns": {owns: []string{"pkg/a/x.go"}, parallel: 2, in: 2,
			want: func(a string) store.Wait {
				return store.Wait{Kind: store.WaitTask, Tasks: []string{a}, Detail: "pkg/a/x.go"}
			},
			text: func(a string) string { return "waiting: shares pkg/a/x.go with " + a + " (running)" }},
		"no free agent slot": {owns: []string{"b.go"}, parallel: 1, in: 5,
			want: func(string) store.Wait {
				return store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 1}
			},
			text: func(string) string { return "waiting for a free agent slot (max_parallel = 1)" }},
		"max_in_flight": {owns: []string{"b.go"}, parallel: 1, in: 1,
			want: func(string) store.Wait {
				return store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotInFlight, Limit: 1}
			},
			text: func(string) string { return "waiting: max_in_flight = 1 tasks started" }},
		"battery": {owns: []string{"b.go"}, parallel: 1, in: 1, battery: 1,
			want: func(string) store.Wait {
				return store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotInFlight, Limit: 1, Detail: store.WaitDetailBattery}
			},
			text: func(string) string { return "waiting: on battery, one agent at a time" }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a", owns: []string{"pkg/a/**"}}, task{id: "b", owns: tc.owns})
			a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
			f := newFake(s, a)
			lim := &liveCfgLimits{parallel: tc.parallel, in: tc.in}
			sch := &Scheduler{Store: s, MaxParallel: tc.parallel, Limits: lim.get, RunTask: f.run, Sleep: pollSleep,
				BatteryAgents: func() int { return tc.battery }}
			ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
			if got := f.waitStartUntil(t, ended); got != a {
				t.Fatalf("started %s, want %s", got, a)
			}
			stwAwait(t, s, b, tc.want(a), tc.text(a), ended)
			f.release[a] <- store.TaskVerified
			swrEnd(t, s, ch, a, b)
			if w := stwWait(t, s, b); !w.IsZero() {
				t.Errorf("wait of b after the run = %+v, want none", w)
			}
		})
	}
}

func TestSchedulerRecordsTypedWaitForCIFix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "k"}, task{id: "a"}, task{id: "b"})
	k, a, b := store.TaskID(g, "k"), store.TaskID(g, "a"), store.TaskID(g, "b")
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(ctx, k, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	f := newFake(s, a)
	kw := newFakeCommand(s)
	kw.release <- nil
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 2, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunAll(ctx, sch, RunOptions{Goal: g, Commands: kw})
	f.waitStartUntil(t, ended)
	kwQueue(t, s, store.CommandCIFix, k)
	stwAwait(t, s, b, store.Wait{Kind: store.WaitTask, Tasks: []string{k}, For: store.WaitForCIFix},
		"waiting: CI fix of "+k+" takes the next agent slot", ended)
	f.release[a] <- store.TaskVerified
	waitAll(t, ch)
}

func TestSchedulerRecordsTypedWaitForARedoneDependency(t *testing.T) {
	t.Parallel()
	r := prwStart(t)
	r.prwFinish(t, r.p, store.TaskVerified)
	r.prwRedo(t)
	stwAwait(t, r.s, r.c, store.Wait{Kind: store.WaitParent, Tasks: []string{r.p}, For: store.WaitForRedo}, r.prwReason(), r.ended)
	r.f.release[r.p] <- store.TaskVerified
	r.f.release[r.q] <- store.TaskVerified
	r.prwStarts(t, r.c)
	r.f.release[r.c] <- store.TaskVerified
	swrEnd(t, r.s, r.ch, r.p, r.q, r.c)
}

func TestSchedulerRecordsTypedWaitForARedBase(t *testing.T) {
	t.Parallel()
	pkg := "example.com/m/internal/a"
	var many []store.BaseCITest
	for _, n := range []string{"T1", "T2", "T3", "T4", "T5", "T6", "T7"} {
		many = append(many, store.BaseCITest{Pkg: pkg, Name: n})
	}
	for name, tc := range map[string]struct {
		checks       []store.BaseCICheck
		detail, text string
	}{
		"one test": {[]store.BaseCICheck{namedCheck(store.BaseCITest{Pkg: pkg, Name: "TestA"})}, pkg + " TestA", pkg + " TestA"},
		"more tests than are named": {[]store.BaseCICheck{namedCheck(many...)},
			pkg + " T1, " + pkg + " T2, " + pkg + " T3, " + pkg + " T4, " + pkg + " T5 and 2 more",
			pkg + " T1, " + pkg + " T2, " + pkg + " T3, " + pkg + " T4, " + pkg + " T5 and 2 more"},
		"no failing check": {nil, "", "its checks"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			s, g := newGoal(t, task{id: "a", owns: []string{"internal/a/**"}})
			a := store.TaskID(g, "a")
			recordBase(t, s, root, redBase(baseHead, tc.checks...))
			out := &syncBuf{}
			sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: newFake(s).run, Out: out, Sleep: pollSleep}
			ch, ended := swsRunAllAsync(context.Background(), sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
				Options: Options{RepoDir: root, BaseReach: newDirReach().reach}})
			stwAwait(t, s, a, store.Wait{Kind: store.WaitBaseRed, Ref: "master", Head: baseHead, Detail: tc.detail},
				"base branch red: master at 1111111 fails "+tc.text+"; starts when it is green", ended)
			recordBase(t, s, root, store.BaseCI{Branch: "master", HeadSHA: baseHead, State: store.BaseCIGreen})
			if r := waitUnreachRun(t, ch, out); r.err != nil {
				t.Fatal(r.err)
			}
			if got := status(t, s, a); got.Status != store.TaskVerified || got.Wait != nil {
				t.Errorf("a = %s with wait %+v after green, want verified with none", got.Status, got.Wait)
			}
		})
	}
}

func TestSchedulerRecordsTypedWaitForAHold(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		ref, text string
		run       func(s *store.Store, fail string) func(context.Context, string) (pipeline.Outcome, error)
		options   func(root string, works func(context.Context) error) Options
	}{
		"host": {store.WaitHoldHost, waitingForHost,
			func(s *store.Store, fail string) func(context.Context, string) (pipeline.Outcome, error) {
				h := newHostFake(s)
				h.fail[fail] = 1
				return h.run
			},
			func(root string, works func(context.Context) error) Options {
				return Options{RepoDir: root, HostCheck: works}
			}},
		"reachable": {store.WaitHoldReachable, waitingForReachable,
			func(s *store.Store, fail string) func(context.Context, string) (pipeline.Outcome, error) {
				u := newUnreachFake(s)
				u.unreach[fail] = 1
				return u.run
			},
			func(root string, works func(context.Context) error) Options {
				return Options{RepoDir: root, Reach: works}
			}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"}, task{id: "b"})
			a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
			works := make(chan struct{})
			out := &syncBuf{}
			sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: tc.run(s, a), Out: out, Sleep: pollSleep}
			ch, ended := swsRunAllAsync(context.Background(), sch, RunOptions{Goal: g, PollInterval: time.Millisecond,
				Options: tc.options(t.TempDir(), func(context.Context) error {
					select {
					case <-works:
						return nil
					default:
						return errors.New("offline")
					}
				})})
			stwAwait(t, s, b, store.Wait{Kind: store.WaitHold, Ref: tc.ref}, tc.text, ended)
			close(works)
			if r := waitUnreachRun(t, ch, out); r.err != nil {
				t.Fatal(r.err)
			}
			if got := status(t, s, b); got.Status != store.TaskVerified || got.Wait != nil {
				t.Errorf("b = %s with wait %+v after the hold, want verified with none", got.Status, got.Wait)
			}
		})
	}
}

func TestSchedulerRecordsTypedWaitReleasesOnlyTheWaitsOfWhatEnded(t *testing.T) {
	t.Parallel()
	ok := func(context.Context) error { return nil }
	for name, tc := range map[string]struct {
		cleared string
		release func(sch *Scheduler, st *runState) error
	}{
		"base green": {"base", func(sch *Scheduler, st *runState) error {
			st.base = &baseHold{head: baseHead}
			_, err := sch.readBase(context.Background(), st)
			return err
		}},
		"host works": {"host", func(sch *Scheduler, st *runState) error {
			st.host = &hostHold{}
			return sch.probeHost(context.Background(), context.Background(), st)
		}},
		"reachable": {"reach", func(sch *Scheduler, st *runState) error {
			st.unreach = &unreachHold{probe: true}
			return sch.probeReach(context.Background(), context.Background(), st)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			s, g := newGoal(t, task{id: "base"}, task{id: "host"}, task{id: "reach"}, task{id: "slot"})
			recordBase(t, s, root, store.BaseCI{Branch: "master", HeadSHA: baseHead, State: store.BaseCIGreen})
			waits := map[string]store.Wait{
				store.TaskID(g, "base"):  {Kind: store.WaitBaseRed, Ref: "master", Head: baseHead},
				store.TaskID(g, "host"):  {Kind: store.WaitHold, Ref: store.WaitHoldHost},
				store.TaskID(g, "reach"): {Kind: store.WaitHold, Ref: store.WaitHoldReachable},
				store.TaskID(g, "slot"):  {Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 1},
			}
			st := stwState(t, s, Options{RepoDir: root, HostCheck: ok, Reach: ok}, waits)
			if err := tc.release(&Scheduler{Store: s}, st); err != nil {
				t.Fatal(err)
			}
			for _, id := range slices.Sorted(maps.Keys(waits)) {
				want := waits[id]
				if id == store.TaskID(g, tc.cleared) {
					want = store.Wait{}
				}
				if got := stwWait(t, s, id); !got.Equal(want) {
					t.Errorf("wait of %s = %+v, want %+v", id, got, want)
				}
			}
		})
	}
}

func TestSchedulerRecordsTypedWaitOnceUntilItChangesOrIsCleared(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"})
	a := store.TaskID(g, "a")
	writes := swrCountWrites(t, s)
	sch := &Scheduler{Store: s}
	st := stwState(t, s, Options{}, map[string]store.Wait{})
	// poll records w for a as a poll does, from the task as it is stored then.
	poll := func(w store.Wait, want int) {
		t.Helper()
		if err := sch.setWait(ctx, st, status(t, s, a), w); err != nil {
			t.Fatal(err)
		}
		if got := stwWait(t, s, a); !got.Equal(w) {
			t.Fatalf("wait = %+v, want %+v", got, w)
		}
		if n := writes(a); n != want {
			t.Fatalf("waits written = %d, want %d", n, want)
		}
	}
	one := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 1}
	two := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2}
	poll(one, 1)
	poll(one, 1)
	// Only the limit differs: the text does too.
	poll(two, 2)
	if err := s.SetWait(ctx, a, store.Wait{}); err != nil {
		t.Fatal(err)
	}
	poll(two, 3)
	poll(two, 3)
}
