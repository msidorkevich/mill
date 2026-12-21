package testenv

import (
	"context"
	"errors"
	"testing"
	"time"
)

// HangLimitWithoutDeadline is what HangLimit returns when there is no deadline to derive it
// from: the binary runs with -timeout=0, or the TB has no Deadline method.
const HangLimitWithoutDeadline = 30 * time.Minute

const (
	// hangMargin is the most HangLimit keeps back before the deadline; with less than ten
	// times as much left, it keeps back a tenth.
	hangMargin = 30 * time.Second
	// hangMinimum is the least HangLimit returns, at and after the deadline.
	hangMinimum = time.Millisecond
	// hangPoll is how long Eventually waits between two checks of its condition.
	hangPoll = 5 * time.Millisecond
)

// HangLimit returns how long a test may wait for something before it has to be taken as
// hung: the time left until shortly before the test binary's deadline (go test -timeout), so
// the test can still fail with its own message and run its cleanups. It is always positive.
// Without a deadline it is HangLimitWithoutDeadline.
//
// Use it instead of a fixed limit, which a loaded machine exceeds without anything hanging.
func HangLimit(t testing.TB) time.Duration {
	// testing.TB lacks Deadline; *testing.T has it.
	if d, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if deadline, ok := d.Deadline(); ok {
			return hangLimitUntil(deadline, time.Now())
		}
	}
	return HangLimitWithoutDeadline
}

// hangLimitUntil is HangLimit for a test binary that ends at deadline, seen at now.
func hangLimitUntil(deadline, now time.Time) time.Duration {
	left := deadline.Sub(now)
	return max(left-min(left/10, hangMargin), hangMinimum)
}

// HangDeadlineNote starts the line HangContext logs when its limit passes: the test then
// failed because the test binary's deadline came near, which a hung test and a test that
// started late on a loaded machine both reach.
const HangDeadlineNote = "testenv: the hang limit passed shortly before the test binary's deadline (go test -timeout)"

// HangContext returns a context that ends after HangLimit and is cancelled when the test
// ends. Goroutines other than the test's wait with it, as they must not call Eventually or
// Receive. When the limit passes while the test runs, it logs HangDeadlineNote, so the
// failure the test reports then is read as reaching the binary's deadline.
func HangContext(t testing.TB) context.Context {
	limit := HangLimit(t)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	logged := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(logged)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Logf("%s: waited %s", HangDeadlineNote, limit)
		}
	})
	t.Cleanup(func() {
		// The note is logged before the test completes, or not at all.
		if !stop() {
			<-logged
		}
		cancel()
	})
	return ctx
}

// Eventually polls cond until it is true, and fails the test naming what if it still is not
// after HangLimit. It must be called from the test goroutine, because it calls t.Fatalf; code
// in other goroutines uses HangContext.
func Eventually(t testing.TB, what string, cond func() bool) {
	t.Helper()
	hangEventually(t, what, cond, HangLimit(t), hangPoll)
}

// hangEventually is Eventually with a given limit and poll interval.
func hangEventually(t testing.TB, what string, cond func() bool, limit, poll time.Duration) {
	t.Helper()
	expired := time.NewTimer(limit)
	defer expired.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for !cond() {
		select {
		case <-tick.C:
		case <-expired.C:
			// The process may not have been scheduled for the whole limit: look once more
			// before blaming the condition.
			if !cond() {
				t.Fatalf("waited %s for %s, and it did not happen", limit, what)
			}
			return
		}
	}
}

// Receive returns the next value from ch, or the zero value if ch is closed. It fails the
// test naming what if neither happens within HangLimit. It must be called from the test
// goroutine, because it calls t.Fatalf; code in other goroutines uses HangContext.
func Receive[T any](t testing.TB, what string, ch <-chan T) T {
	t.Helper()
	limit := HangLimit(t)
	expired := time.NewTimer(limit)
	defer expired.Stop()
	select {
	case v := <-ch:
		return v
	case <-expired.C:
	}
	// Both may have become ready while the process was not scheduled.
	select {
	case v := <-ch:
		return v
	default:
		t.Fatalf("waited %s to receive %s, and nothing arrived", limit, what)
		panic("unreachable: Fatalf returned")
	}
}
