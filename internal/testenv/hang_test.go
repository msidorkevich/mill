package testenv

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hangFakeTB has a deadline of its own and records Fatalf instead of failing the real test;
// Fatalf ends the calling goroutine like testing.T.Fatalf does.
type hangFakeTB struct {
	testing.TB
	deadline time.Time
	msg      string
	logs     chan string // receives what Logf logs, when set
}

func (f *hangFakeTB) Logf(format string, args ...any) {
	if f.logs != nil {
		f.logs <- fmt.Sprintf(format, args...)
	}
}

func (f *hangFakeTB) Helper() {}

func (f *hangFakeTB) Deadline() (time.Time, bool) { return f.deadline, !f.deadline.IsZero() }

func (f *hangFakeTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// hangPast returns a TB whose deadline has passed, so its waits expire at once.
func hangPast(t *testing.T) *hangFakeTB {
	return &hangFakeTB{TB: t, deadline: time.Unix(1, 0)}
}

// hangRun runs fn on its own goroutine, so a Goexit from hangFakeTB.Fatalf ends only fn.
func hangRun(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func TestHangLimitEndsShortlyBeforeTheDeadline(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left, want time.Duration
	}{
		{10 * time.Minute, 10*time.Minute - 30*time.Second},
		{2 * time.Hour, 2*time.Hour - 30*time.Second},
		{10 * time.Second, 9 * time.Second},
		{time.Millisecond / 2, time.Millisecond},
		{0, time.Millisecond},
		{-time.Hour, time.Millisecond},
	} {
		if got := hangLimitUntil(now.Add(c.left), now); got != c.want {
			t.Errorf("limit with %s left = %s, want %s", c.left, got, c.want)
		}
	}
}

func TestHangLimitWithoutADeadlineIsTheConstant(t *testing.T) {
	// The embedded TB hides Deadline.
	if got := HangLimit(struct{ testing.TB }{t}); got != HangLimitWithoutDeadline {
		t.Errorf("limit of a TB without Deadline = %s, want %s", got, HangLimitWithoutDeadline)
	}
	if got := HangLimit(&hangFakeTB{TB: t}); got != HangLimitWithoutDeadline {
		t.Errorf("limit without a deadline = %s, want %s", got, HangLimitWithoutDeadline)
	}
}

func TestHangContextIsCancelledWhenTheTestEnds(t *testing.T) {
	var ctx context.Context
	t.Run("inner", func(t *testing.T) {
		ctx = HangContext(t)
		if err := ctx.Err(); err != nil {
			t.Fatalf("context ended during the test: %v", err)
		}
	})
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("context error after the test = %v, want %v", err, context.Canceled)
	}
}

func TestHangContextEndsAtTheLimit(t *testing.T) {
	ctx := HangContext(hangPast(t))
	<-ctx.Done()
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestHangContextNotesTheBinaryDeadlineWhenTheLimitPasses(t *testing.T) {
	tb := hangPast(t)
	tb.logs = make(chan string, 1)
	ctx := HangContext(tb)
	<-ctx.Done()
	got := Receive(t, "the note of the passed hang limit", tb.logs)
	if !strings.HasPrefix(got, HangDeadlineNote) {
		t.Fatalf("logged %q, want it to start with %q", got, HangDeadlineNote)
	}
}

func TestHangContextNotesNothingWhenTheTestEndsFirst(t *testing.T) {
	logs := make(chan string, 1)
	t.Run("inner", func(t *testing.T) {
		HangContext(&hangFakeTB{TB: t, deadline: time.Now().Add(time.Hour), logs: logs})
	})
	select {
	case got := <-logs:
		t.Fatalf("logged %q for a test that ended before the limit", got)
	default:
	}
}

func TestEventuallyReturnsAsSoonAsTheConditionHolds(t *testing.T) {
	calls := 0
	Eventually(t, "the first check", func() bool { calls++; return true })
	if calls != 1 {
		t.Fatalf("condition checked %d times, want 1", calls)
	}
	calls = 0
	Eventually(t, "the third check", func() bool { calls++; return calls == 3 })
	if calls != 3 {
		t.Fatalf("condition checked %d times, want 3", calls)
	}
}

func TestEventuallyChecksOnceMoreAfterTheLimit(t *testing.T) {
	fake := hangPast(t)
	calls := 0
	// The poll interval is never reached, so only the last check can be the second one.
	hangRun(func() {
		hangEventually(fake, "the last check", func() bool { calls++; return calls == 2 }, time.Millisecond, time.Hour)
	})
	if fake.msg != "" || calls != 2 {
		t.Fatalf("failure %q after %d checks, want success on the second", fake.msg, calls)
	}
}

func TestEventuallyFailsNamingWhatWasWaitedFor(t *testing.T) {
	fake := hangPast(t)
	returned := false
	hangRun(func() {
		Eventually(fake, "the marker file", func() bool { return false })
		returned = true
	})
	if returned || !strings.Contains(fake.msg, "the marker file") {
		t.Fatalf("returned = %v, failure %q, want a failure naming the marker file", returned, fake.msg)
	}
}

func TestReceiveReturnsTheValueOrZeroWhenClosed(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 7
	if got := Receive(t, "a number", ch); got != 7 {
		t.Fatalf("received %d, want 7", got)
	}
	close(ch)
	if got := Receive(t, "the close", ch); got != 0 {
		t.Fatalf("received %d from a closed channel, want 0", got)
	}
}

func TestReceiveFailsNamingWhatWasWaitedFor(t *testing.T) {
	fake := hangPast(t)
	returned := false
	hangRun(func() {
		Receive(fake, "the worker's result", make(chan int))
		returned = true
	})
	if returned || !strings.Contains(fake.msg, "the worker's result") {
		t.Fatalf("returned = %v, failure %q, want a failure naming the worker's result", returned, fake.msg)
	}
}
