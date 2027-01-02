package scheduler

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ssSleeper is pollSleep that counts the waits Run begins.
type ssSleeper struct {
	mu    sync.Mutex
	waits int
}

func (p *ssSleeper) sleep(ctx context.Context, d time.Duration) error {
	p.mu.Lock()
	p.waits++
	p.mu.Unlock()
	return pollSleep(ctx, d)
}

// ssAwaitWaits polls until Run has begun at least n more waits than it had at the call,
// failing at once when end, the run, has ended first.
func (p *ssSleeper) ssAwaitWaits(t *testing.T, n int, end testenv.End) {
	t.Helper()
	p.mu.Lock()
	target := p.waits + n
	p.mu.Unlock()
	testenv.EventuallyUntil(t, fmt.Sprintf("Run to begin %d waits", target), func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.waits >= target
	}, end)
}

// ssAwaitTryTake polls until TryTake succeeds and returns its release. It fails at once when
// end, the run that frees the slot, has ended first.
func ssAwaitTryTake(t *testing.T, slots *AgentSlots, end testenv.End) func() {
	t.Helper()
	var release func()
	testenv.EventuallyUntil(t, "a free agent slot", func() bool {
		r, ok := slots.TryTake()
		release = r
		return ok
	}, end)
	return release
}

func TestSchedulerSharedAgentSlotsHeldSlotDelaysStartUntilReleased(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	slots := NewAgentSlots(1)
	release, ok := slots.TryTake()
	if !ok {
		t.Fatal("TryTake on fresh slots failed")
	}
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, Slots: slots, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	// Run polls several times with the only slot held elsewhere: a's attempt stays queued.
	p.ssAwaitWaits(t, 3, ended)
	f.noStart(t)
	if cmds := aexCommands(t, s, a); len(cmds) != 1 || cmds[0].State != store.CommandQueued {
		t.Fatalf("commands of a = %+v while the only agent slot is held, want one queued", cmds)
	}

	release()
	release() // a second call must not free a slot the scheduler now holds
	if got := f.waitStartUntil(t, ended); got != a {
		t.Fatalf("started %s, want %s", got, a)
	}
	// b waits for a's slot.
	f.release[a] <- store.TaskVerified
	if got := f.waitStartUntil(t, ended); got != b {
		t.Fatalf("started %s, want %s", got, b)
	}
	f.release[b] <- store.TaskVerified

	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	if f.index("end "+a) > f.index("start "+b) || f.maxActive != 1 {
		t.Fatalf("events %v, max active %d: want a then b, one at a time", f.events, f.maxActive)
	}
}

func TestSchedulerSharedAgentSlotsTryTakeFailsWhileTasksHoldEverySlot(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	slots := NewAgentSlots(2)
	sch := &Scheduler{Store: s, MaxParallel: 2, Slots: slots, RunTask: f.run, Sleep: pollSleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	started := map[string]bool{f.waitStartUntil(t, ended): true, f.waitStartUntil(t, ended): true}
	if !started[a] || !started[b] {
		t.Fatalf("started %v, want a and b", started)
	}
	if _, ok := slots.TryTake(); ok {
		t.Fatal("TryTake succeeded while the scheduler's tasks hold every slot")
	}

	// Once a ends its slot is free again.
	f.release[a] <- store.TaskVerified
	release := ssAwaitTryTake(t, slots, ended)
	if _, ok := slots.TryTake(); ok {
		t.Fatal("TryTake succeeded with b running and the other slot taken")
	}
	release()
	f.release[b] <- store.TaskVerified

	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
}

func TestSchedulerSharedAgentSlotsOfAnotherSizeAreRejected(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	sch := &Scheduler{Store: s, MaxParallel: 2, Slots: NewAgentSlots(3), RunTask: newFake(s).run, Sleep: pollSleep}
	_, err := sch.RunGoal(context.Background(), g, Options{})
	if err == nil || !strings.Contains(err.Error(), "3") || !strings.Contains(err.Error(), "max_parallel is 2") {
		t.Fatalf("err = %v, want an error naming 3 slots and max_parallel 2", err)
	}
	if st := status(t, s, store.TaskID(g, "a")); st.Status != store.TaskPending {
		t.Fatalf("a = %s, want pending: nothing may start", st.Status)
	}
}
