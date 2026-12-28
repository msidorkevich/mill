package scheduler

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// batteryWaitReasonOf returns the wait reason of id as the store has it.
func batteryWaitReasonOf(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	return gateWaitInFlightStatus(t, s, id).WaitReason
}

func TestBatteryWaitReasonNamesBatteryModeAndFollowsIt(t *testing.T) {
	t.Parallel()
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d agents", n), func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
			a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
			r := gateWaitInFlightNew(s, a, b, c)
			p := newPoller()
			var battery atomic.Int64
			battery.Store(int64(n))
			sch := &Scheduler{Store: s, MaxParallel: n, MaxInFlight: n, RunTask: r.run, Sleep: p.sleep,
				Limits:        func() (int, int, int) { return n, n, 0 },
				BatteryAgents: func() int { return int(battery.Load()) }}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ch, ended := swsRunGoal(ctx, sch, g, Options{})

			for range n {
				testenv.ReceiveUntil(t, "a task to start", r.started, ended)
			}
			want := "waiting: on battery, one agent at a time"
			if n > 1 {
				want = fmt.Sprintf("waiting: on battery, %d agents at a time", n)
			}
			// The last task cannot start; Run keeps polling until it says why.
			last := c
			if n == 1 {
				last = b
			}
			testenv.EventuallyUntil(t, "the battery wait reason", func() bool {
				p.poke(t, ended)
				return batteryWaitReasonOf(t, s, last) == want
			}, ended)
			// Battery mode stops: the same bound is reported as max_in_flight.
			battery.Store(0)
			want = fmt.Sprintf("waiting: max_in_flight = %d tasks started", n)
			testenv.EventuallyUntil(t, "the max_in_flight wait reason", func() bool {
				p.poke(t, ended)
				return batteryWaitReasonOf(t, s, last) == want
			}, ended)
			for _, id := range []string{a, b, c} {
				r.cmd[id] <- store.TaskVerified
			}
			gateWaitInFlightTick(ctx, p)
			if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
				t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
			}
		})
	}
}

func TestBatteryWaitReasonAbsentWithoutBatteryMode(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	r := gateWaitInFlightNew(s, a, b)
	p := newPoller()
	sch := &Scheduler{Store: s, MaxParallel: 1, MaxInFlight: 1, RunTask: r.run, Sleep: p.sleep,
		Limits: func() (int, int, int) { return 1, 1, 0 }}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ch, ended := swsRunGoal(ctx, sch, g, Options{})

	testenv.ReceiveUntil(t, "a task to start", r.started, ended)
	gateWaitInFlightStaysPending(t, s, p, b, 1, ended)
	for _, id := range []string{a, b} {
		r.cmd[id] <- store.TaskVerified
	}
	gateWaitInFlightTick(ctx, p)
	if res := wait(t, ch); res.err != nil || res.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", res.res, res.err)
	}
}
