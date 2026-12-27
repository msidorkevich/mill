package cli

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// stallRig is a stall report of a run whose clock and waits the test drives.
type stallRig struct {
	mu      sync.Mutex
	clock   time.Time
	out     *lockedWriter
	buf     *syncBuffer
	wake    chan struct{}
	waiting chan struct{}
}

func (r *stallRig) now() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.clock
}

func (r *stallRig) advance(d time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clock = r.clock.Add(d)
}

// startStallRig starts the report on a repository where this process claims g1/a. It returns
// once the report waits for its first wake.
func startStallRig(t *testing.T) *stallRig {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	nrcMove(t, root, "g1/a", "rebasing onto main")
	r := &stallRig{clock: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC), buf: &syncBuffer{},
		wake: make(chan struct{}), waiting: make(chan struct{})}
	r.out = &lockedWriter{w: r.buf, now: r.now, last: r.clock}
	env := Env{Stdout: r.out, Stderr: &syncBuffer{}, Now: r.now,
		StallWait: func(ctx context.Context, d time.Duration) bool {
			select {
			case r.waiting <- struct{}{}:
			case <-ctx.Done():
				return false
			}
			select {
			case <-r.wake:
				return true
			case <-ctx.Done():
				return false
			}
		}}
	s := openTestStore(t, root)
	stop := startStallReport(context.Background(), env, s, r.out)
	t.Cleanup(stop)
	testenv.Receive(t, "the report to wait", r.waiting)
	return r
}

// tick ends one wait of the report and returns after it processed that wake.
func (r *stallRig) tick(t *testing.T) {
	t.Helper()
	ctx := testenv.HangContext(t)
	select {
	case r.wake <- struct{}{}:
	case <-ctx.Done():
		t.Fatal("the report never waited")
	}
	testenv.Receive(t, "the report to wait again", r.waiting)
}

func (r *stallRig) lines() int {
	return strings.Count(r.buf.String(), "mill run: no progress for")
}

func TestRunStallReportNamesClaimedTaskAfterThirtyMinutes(t *testing.T) {
	r := startStallRig(t)
	r.advance(31 * time.Minute)
	r.tick(t)
	out := r.buf.String()
	if r.lines() != 1 || !strings.Contains(out, "no progress for 31m0s; waiting on: ") ||
		!strings.Contains(out, "g1/a") || !strings.Contains(out, "rebasing onto main") {
		t.Fatalf("stall line missing the task and phase:\n%s", out)
	}
}

func TestRunStallReportPrintsNothingBeforeThirtyMinutes(t *testing.T) {
	r := startStallRig(t)
	r.advance(29 * time.Minute)
	r.tick(t) // returns once this wake is processed
	if out := r.buf.String(); out != "" {
		t.Fatalf("output before 30 minutes:\n%s", out)
	}
}

func TestRunStallReportRepeatsOnlyAfterAnotherThirtyMinutes(t *testing.T) {
	r := startStallRig(t)
	r.advance(30 * time.Minute)
	r.tick(t)
	r.advance(29 * time.Minute) // 59 minutes since the last write, 29 since the report
	r.tick(t)
	if n := r.lines(); n != 1 {
		t.Fatalf("%d stall lines after 59 minutes, want 1:\n%s", n, r.buf.String())
	}
	r.advance(time.Minute)
	r.tick(t)
	if n := r.lines(); n != 2 {
		t.Fatalf("%d stall lines after 60 minutes, want 2:\n%s", n, r.buf.String())
	}
	if !strings.Contains(r.buf.String(), "no progress for 1h0m0s") {
		t.Fatalf("second line does not count from the last write:\n%s", r.buf.String())
	}
}

func TestRunStallReportDoesNotCountItselfAsProgress(t *testing.T) {
	r := startStallRig(t)
	r.advance(30 * time.Minute)
	r.tick(t)
	if got := r.out.lastWrite(); !got.Equal(time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)) {
		t.Fatalf("the stall line moved the last write to %v", got)
	}
	// Real output resets the quiet time.
	r.advance(time.Minute)
	if _, err := r.out.Write([]byte("progress\n")); err != nil {
		t.Fatal(err)
	}
	r.advance(29 * time.Minute)
	r.tick(t)
	if n := r.lines(); n != 1 {
		t.Fatalf("%d stall lines, want 1 after progress:\n%s", n, r.buf.String())
	}
}
