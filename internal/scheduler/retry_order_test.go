package scheduler

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// roLog is one ordered record of the scheduler's log lines and Reprepare calls.
type roLog struct {
	mu    sync.Mutex
	lines []string
	part  string
}

// Write takes the scheduler's output, one entry per line.
func (l *roLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.part += string(p)
	for {
		i := strings.IndexByte(l.part, '\n')
		if i < 0 {
			break
		}
		l.lines = append(l.lines, l.part[:i])
		l.part = l.part[i+1:]
	}
	return len(p), nil
}

// reprepare is a Reprepare callback that records "reprepare <id>" and leaves the task pending.
func (l *roLog) reprepare(ctx context.Context, t store.Task) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, "reprepare "+t.ID)
	return nil
}

func (l *roLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.lines)
}

// index is the position of the first entry equal to line, or -1.
func (l *roLog) index(line string) int {
	return slices.Index(l.list(), line)
}

// count is the number of entries equal to line.
func (l *roLog) count(line string) int {
	n := 0
	for _, x := range l.list() {
		if x == line {
			n++
		}
	}
	return n
}

// roStaleChild gives parent a branch, child a branch started at parent's head, then moves
// parent's branch on so child's starting point is stale once parent is verified.
func roStaleChild(r *repo, s *store.Store, parent, child string) {
	r.t.Helper()
	pb, cb := "mill/"+strings.ReplaceAll(parent, "/", "-"), "mill/"+strings.ReplaceAll(child, "/", "-")
	r.branch(s, parent, pb, r.git("rev-parse", "main"))
	r.branch(s, child, cb, r.git("rev-parse", pb))
	r.commit(pb, strings.ReplaceAll(parent, "/", "-")+"-2.txt")
	r.git("checkout", "-q", "main")
}

// roNeverBlocked fails when the log shows id blocked.
func roNeverBlocked(t *testing.T, l *roLog, id string) {
	t.Helper()
	for _, x := range l.list() {
		if strings.HasPrefix(x, id+": "+store.TaskBlocked) {
			t.Errorf("%s was blocked: %q\nlog:\n%s", id, x, strings.Join(l.list(), "\n"))
		}
	}
}

func TestRetryBlockedReprepresParentsBeforeChildren(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The child "a" comes before its parent "z" by id and in the plan; "m" depends on the
	// verified "p".
	s, g := newGoal(t, task{id: "a", deps: []string{"z"}}, task{id: "m", deps: []string{"p"}}, task{id: "p"}, task{id: "z"})
	p, z, a, m := store.TaskID(g, "p"), store.TaskID(g, "z"), store.TaskID(g, "a"), store.TaskID(g, "m")
	r := newRepo(t)
	roStaleChild(r, s, z, a)
	roStaleChild(r, s, p, m)
	setStatuses(t, s, store.TaskVerified, p)
	setStatuses(t, s, store.TaskBlocked, a, z, m)

	l := &roLog{}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 1, RunTask: f.run, Sleep: pollSleep, Out: l}
	res, err := sch.RunGoal(ctx, g, Options{RetryBlocked: true, Reprepare: l.reprepare, RepoDir: r.dir, BaseBranch: "main"})
	log := strings.Join(l.list(), "\n")
	if err != nil || res.Status != store.GoalDone {
		t.Fatalf("retry run = %+v, %v\n%s", res, err, log)
	}
	back := func(id string) int { return l.index(id + ": back to pending (" + ReasonRetry + ")") }
	if back(z) < 0 || back(a) < 0 || back(m) < 0 {
		t.Fatalf("not every reset task was logged back to pending:\n%s", log)
	}
	if back(z) > back(a) {
		t.Errorf("child %s logged back to pending before its parent %s:\n%s", a, z, log)
	}
	// m's parent is still verified: it is re-prepared at once, before anything starts.
	if rm, first := l.index("reprepare "+m), l.index(z+": started"); rm < 0 || rm > first {
		t.Errorf("want reprepare %s before %s starts:\n%s", m, z, log)
	}
	// a's parent went back to pending: a is re-prepared only after z is verified again.
	if ra, vz := l.index("reprepare "+a), l.index(z+": started"); ra < vz || f.index("end "+z) < 0 {
		t.Errorf("want reprepare %s after %s ran again:\n%s", a, z, log)
	}
	if ra, sa := l.index("reprepare "+a), l.index(a+": started"); ra < 0 || sa < ra {
		t.Errorf("want reprepare %s right before it starts:\n%s", a, log)
	}
	for _, id := range []string{a, m} {
		if n := l.count("reprepare " + id); n != 1 {
			t.Errorf("Reprepare called %d times for %s, want once:\n%s", n, id, log)
		}
		roNeverBlocked(t, l, id)
	}
	if tk := status(t, s, a); tk.Status != store.TaskVerified {
		t.Errorf("%s = %s (%s), want verified", a, tk.Status, tk.Reason)
	}
}

func TestRetryBlockedChildWaitsForParentVerifiedBeforeReprepare(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "z"}, task{id: "a", deps: []string{"z"}})
	z, a := store.TaskID(g, "z"), store.TaskID(g, "a")
	r := newRepo(t)
	roStaleChild(r, s, z, a)
	setStatuses(t, s, store.TaskBlocked, z, a)

	l := &roLog{}
	f := newFake(s, z)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep, Out: l}
	ch, ended := swsRunGoal(ctx, sch, g, Options{RetryBlocked: true, Reprepare: l.reprepare, RepoDir: r.dir, BaseBranch: "main"})
	if got := f.waitStartUntil(t, ended); got != z {
		t.Fatalf("first start = %s, want %s", got, z)
	}
	// While the parent runs, the child waits pending: not re-prepared, not blocked.
	if n := l.count("reprepare " + a); n != 0 {
		t.Errorf("%s re-prepared while its parent %s was still running:\n%s", a, z, strings.Join(l.list(), "\n"))
	}
	if tk := status(t, s, a); tk.Status != store.TaskPending {
		t.Errorf("%s = %s (%s) while its parent runs, want pending", a, tk.Status, tk.Reason)
	}
	f.release[z] <- store.TaskVerified
	rr := wait(t, ch, func() string { return strings.Join(l.list(), "\n") }, func() string { return taskStates(s, z, a) })
	log := strings.Join(l.list(), "\n")
	if rr.err != nil || rr.res.Status != store.GoalDone {
		t.Fatalf("retry run = %+v, %v\n%s", rr.res, rr.err, log)
	}
	if n := l.count("reprepare " + a); n != 1 {
		t.Errorf("Reprepare called %d times for %s, want once:\n%s", n, a, log)
	}
	ez, ra, sa := f.index("end "+z), l.index("reprepare "+a), l.index(a+": started")
	if ez < 0 || ra < l.index(z+": started") || sa < ra {
		t.Errorf("want %s run, then reprepare %s, then %s started:\n%s", z, a, a, log)
	}
	if !strings.Contains(log, a+": dependencies changed since preparation; rebased") {
		t.Errorf("log lacks the rebase line for %s:\n%s", a, log)
	}
	roNeverBlocked(t, l, a)
	if tk := status(t, s, a); tk.Status != store.TaskVerified {
		t.Errorf("%s = %s (%s), want verified", a, tk.Status, tk.Reason)
	}
}
