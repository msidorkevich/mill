package scheduler

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// liveCfgLimits are limits a test changes while Run runs.
type liveCfgLimits struct {
	mu           sync.Mutex
	parallel, in int
}

func (l *liveCfgLimits) set(parallel, in int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.parallel, l.in = parallel, in
}

func (l *liveCfgLimits) get() (int, int, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.parallel, l.in, 1
}

func TestLiveLimitsRaisedMaxParallelStartsMoreTasks(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"})
	a, b, c := store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c")
	f := newFake(s, a, b, c)
	lim := &liveCfgLimits{parallel: 1}
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, Limits: lim.get, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	first := f.waitStartUntil(t, ended)
	p.ssAwaitWaits(t, 2, ended)
	f.noStart(t)

	lim.set(3, 0)
	started := map[string]bool{first: true, f.waitStartUntil(t, ended): true, f.waitStartUntil(t, ended): true}
	if !started[a] || !started[b] || !started[c] {
		t.Fatalf("started %v, want a, b and c running at once", started)
	}
	for _, id := range []string{a, b, c} {
		f.release[id] <- store.TaskVerified
	}
	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	if f.maxActive != 3 {
		t.Fatalf("max active %d, want 3", f.maxActive)
	}
}

func TestLiveLimitsLoweredMaxParallelOnlyStopsNewStarts(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c"}, task{id: "d"})
	ids := []string{store.TaskID(g, "a"), store.TaskID(g, "b"), store.TaskID(g, "c"), store.TaskID(g, "d")}
	f := newFake(s, ids...)
	lim := &liveCfgLimits{parallel: 2}
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 2, Limits: lim.get, RunTask: f.run, Sleep: p.sleep}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})

	one, two := f.waitStartUntil(t, ended), f.waitStartUntil(t, ended)
	lim.set(1, 0)
	// Ending one of the two running tasks frees no slot under the new limit: the other still
	// holds the only one.
	f.release[one] <- store.TaskVerified
	p.ssAwaitWaits(t, 2, ended)
	f.noStart(t)
	f.release[two] <- store.TaskVerified
	three := f.waitStartUntil(t, ended)
	p.ssAwaitWaits(t, 2, ended)
	f.noStart(t)
	f.release[three] <- store.TaskVerified
	f.release[f.waitStartUntil(t, ended)] <- store.TaskVerified

	r := wait(t, ch)
	if r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
}

func TestLiveLimitsResizeSharedAgentSlots(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	slots := NewAgentSlots(1)
	lim := &liveCfgLimits{parallel: 1}
	// MaxParallel differs from the size an earlier run left the shared slots at: with Limits
	// set, Run resizes them instead of refusing.
	sch := &Scheduler{Store: s, MaxParallel: 2, Slots: slots, Limits: lim.get, RunTask: f.run, Sleep: pollSleep}
	lim.set(2, 0)
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	started := map[string]bool{f.waitStartUntil(t, ended): true, f.waitStartUntil(t, ended): true}
	if !started[a] || !started[b] {
		t.Fatalf("started %v, want a and b", started)
	}
	if _, ok := slots.TryTake(); ok {
		t.Fatal("TryTake succeeded while the tasks hold both resized slots")
	}
	f.release[a] <- store.TaskVerified
	f.release[b] <- store.TaskVerified
	if r := wait(t, ch); r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
}

func TestLiveLimitsInvalidLimitsKeepThePreviousOnesAndArePrintedOnce(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	a, b := store.TaskID(g, "a"), store.TaskID(g, "b")
	f := newFake(s, a, b)
	lim := &liveCfgLimits{parallel: 0}
	var out liveCfgBuf
	p := &ssSleeper{}
	sch := &Scheduler{Store: s, MaxParallel: 1, Limits: lim.get, RunTask: f.run, Sleep: p.sleep, Out: &out}
	ch, ended := swsRunGoal(context.Background(), sch, g, Options{})
	first := f.waitStartUntil(t, ended)
	p.ssAwaitWaits(t, 3, ended)
	f.noStart(t)
	f.release[first] <- store.TaskVerified
	f.release[f.waitStartUntil(t, ended)] <- store.TaskVerified
	if r := wait(t, ch); r.err != nil || r.res.Status != store.GoalDone {
		t.Fatalf("RunGoal = %+v, %v", r.res, r.err)
	}
	if n := strings.Count(out.String(), "is not valid"); n != 1 {
		t.Fatalf("%d invalid-limit lines, want 1:\n%s", n, out.String())
	}
}

// liveCfgBuf is a strings.Builder safe for concurrent writes.
type liveCfgBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *liveCfgBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *liveCfgBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
