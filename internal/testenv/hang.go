package testenv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

// HangLimitWithoutDeadline is what HangLimit returns when nothing else limits the wait: there
// is no deadline (the binary runs with -timeout=0, or the TB has no Deadline method) and
// MILL_TEST_HANG_LIMIT is 0.
const HangLimitWithoutDeadline = 30 * time.Minute

const (
	// hangTestLimit is the per-test limit when hangTestLimitEnv is not set.
	hangTestLimit = 3 * time.Minute
	// hangTestLimitEnv names the variable that replaces hangTestLimit.
	hangTestLimitEnv = "MILL_TEST_HANG_LIMIT"
	// hangMargin is the most HangLimit keeps back before the deadline; with less than ten
	// times as much left, it keeps back a tenth.
	hangMargin = 30 * time.Second
	// hangMinimum is the least HangLimit returns, at and after the deadline.
	hangMinimum = time.Millisecond
	// hangPoll is how long Eventually waits between two checks of its condition.
	hangPoll = 5 * time.Millisecond
)

// HangLimit returns how long a test may wait for something before it has to be taken as
// hung: the per-test limit, or the time left until shortly before the test binary's deadline
// (go test -timeout) when that is not more, so the test can still fail with its own message
// and run its cleanups. It is always positive. It is measured from the moment of the call.
//
// The per-test limit is 3 minutes. MILL_TEST_HANG_LIMIT replaces it with a Go duration such
// as "5m", and "0" removes it. Any other value fails the test and leaves the 3 minutes.
// Without a deadline the result is the per-test limit, or HangLimitWithoutDeadline when there
// is none.
//
// Use it instead of a fixed limit, which a loaded machine exceeds without anything hanging.
func HangLimit(t testing.TB) time.Duration {
	t.Helper()
	limit, _ := hangLimit(t)
	return limit
}

// hangLimit is HangLimit, also saying whether the per-test limit is what set it.
func hangLimit(t testing.TB) (limit time.Duration, perTestWon bool) {
	t.Helper()
	perTest, err := hangParseTestLimit(os.Getenv(hangTestLimitEnv))
	if err != nil {
		// Not Fatalf: this may run on a goroutine other than the test's.
		t.Errorf("%v", err)
		perTest = hangTestLimit
	}
	var deadline time.Time
	// testing.TB lacks Deadline; *testing.T has it.
	if d, ok := t.(interface{ Deadline() (time.Time, bool) }); ok {
		if at, ok := d.Deadline(); ok {
			deadline = at
		}
	}
	return hangPickLimit(perTest, deadline, time.Now())
}

// hangParseTestLimit turns the value of MILL_TEST_HANG_LIMIT into the per-test limit; zero
// means there is none.
func hangParseTestLimit(value string) (time.Duration, error) {
	if value == "" {
		return hangTestLimit, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("testenv: invalid %s %q: set it to a Go duration such as \"5m\", or \"0\" for no per-test limit", hangTestLimitEnv, value)
	}
	return d, nil
}

// hangPickLimit is the limit of a wait that starts at now, and whether the per-test limit is
// what set it. A zero perTest means no per-test limit, a zero deadline no deadline. On a tie
// the deadline wins.
func hangPickLimit(perTest time.Duration, deadline, now time.Time) (limit time.Duration, perTestWon bool) {
	if deadline.IsZero() {
		if perTest == 0 {
			return HangLimitWithoutDeadline, false
		}
		return perTest, true
	}
	left := hangLimitUntil(deadline, now)
	if perTest > 0 && perTest < left {
		return perTest, true
	}
	return left, false
}

// hangLimitUntil is the limit that a test binary ending at deadline, seen at now, allows.
func hangLimitUntil(deadline, now time.Time) time.Duration {
	left := deadline.Sub(now)
	return max(left-min(left/10, hangMargin), hangMinimum)
}

// HangTestLimitNote starts the line HangContext logs when the per-test limit passes.
const HangTestLimitNote = "testenv: the per-test hang limit passed (set " + hangTestLimitEnv + " to raise it on a slow host)"

// HangDeadlineNote starts the line HangContext logs when any other limit passes: the test then
// failed because the test binary's deadline came near, which a hung test and a test that
// started late on a loaded machine both reach.
const HangDeadlineNote = "testenv: the hang limit passed shortly before the test binary's deadline (go test -timeout)"

// HangContext returns a context that ends after HangLimit and is cancelled when the test
// ends. Goroutines other than the test's wait with it, as they must not call Eventually or
// Receive. When the limit passes while the test runs, it logs HangTestLimitNote if that was
// the per-test limit and HangDeadlineNote otherwise, so the failure the test reports then is
// read as reaching that limit or the binary's deadline.
func HangContext(t testing.TB) context.Context {
	t.Helper()
	limit, perTestWon := hangLimit(t)
	note := HangDeadlineNote
	if perTestWon {
		note = HangTestLimitNote
	}
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	logged := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(logged)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Logf("%s: waited %s", note, limit)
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
	hangEventuallyUntil(t, what, cond, End{}, limit, poll)
}

// End is the end of what produces an awaited value or condition, such as a goroutine running
// mill run. A wait given an End fails at once when C is closed, as what it waits for can no
// longer happen.
type End struct {
	// What names what ended, e.g. "mill run returned".
	What string
	// C is closed when it has ended.
	C <-chan struct{}
}

// endedMessage is the failure of a wait for what whose producer ended first.
func endedMessage(what string, end End) string {
	return end.What + " while waiting for " + what + "; it can no longer happen"
}

// EventuallyUntil is Eventually that also fails at once when end.C is closed and cond is
// still false. A cond that becomes true before end.C closes counts as success.
func EventuallyUntil(t testing.TB, what string, cond func() bool, end End) {
	t.Helper()
	hangEventuallyUntil(t, what, cond, end, HangLimit(t), hangPoll)
}

// hangEventuallyUntil is EventuallyUntil with a given limit and poll interval. A zero End
// never ends.
func hangEventuallyUntil(t testing.TB, what string, cond func() bool, end End, limit, poll time.Duration) {
	t.Helper()
	expired := time.NewTimer(limit)
	defer expired.Stop()
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for !cond() {
		select {
		case <-tick.C:
		case <-end.C:
			// The producer may have made cond true just before it ended.
			if !cond() {
				t.Fatalf("%s", endedMessage(what, end))
			}
			return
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

// ReceiveUntil is Receive that also fails at once when end.C is closed and no value is ready.
// A value sent, or a close of ch, before end.C closes counts as success.
func ReceiveUntil[T any](t testing.TB, what string, ch <-chan T, end End) T {
	t.Helper()
	return hangReceiveUntil(t, what, ch, end, HangLimit(t))
}

// hangReceiveUntil is ReceiveUntil with a given limit.
func hangReceiveUntil[T any](t testing.TB, what string, ch <-chan T, end End, limit time.Duration) T {
	t.Helper()
	expired := time.NewTimer(limit)
	defer expired.Stop()
	msg := ""
	select {
	case v := <-ch:
		return v
	case <-end.C:
		msg = endedMessage(what, end)
	case <-expired.C:
		msg = fmt.Sprintf("waited %s to receive %s, and nothing arrived", limit, what)
	}
	// The value may have been sent before the producer ended or while the process was not
	// scheduled.
	select {
	case v := <-ch:
		return v
	default:
		t.Fatalf("%s", msg)
		panic("unreachable: Fatalf returned")
	}
}

// SendUntil sends v on ch. It fails the test naming what if the send is not taken within
// HangLimit, or at once when end.C is closed and the send still cannot be taken. It must be
// called from the test goroutine, because it calls t.Fatalf.
func SendUntil[T any](t testing.TB, what string, ch chan<- T, v T, end End) {
	t.Helper()
	hangSendUntil(t, what, ch, v, end, HangLimit(t))
}

// hangSendUntil is SendUntil with a given limit.
func hangSendUntil[T any](t testing.TB, what string, ch chan<- T, v T, end End, limit time.Duration) {
	t.Helper()
	expired := time.NewTimer(limit)
	defer expired.Stop()
	msg := ""
	select {
	case ch <- v:
		return
	case <-end.C:
		msg = endedMessage(what, end)
	case <-expired.C:
		msg = fmt.Sprintf("waited %s to send %s, and it was not taken", limit, what)
	}
	// The receiver may have become ready before the producer ended or while the process was
	// not scheduled.
	select {
	case ch <- v:
	default:
		t.Fatalf("%s", msg)
	}
}
