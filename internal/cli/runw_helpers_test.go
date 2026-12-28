package cli

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// runwHookTimeout is the hook_timeout of test configs whose hooks must finish: no loaded
// machine reaches it, so it only ends a hook that hangs, and the test's own wait or binary
// deadline reports that first.
const runwHookTimeout = "24h"

// runwEventually is testenv.Eventually that, when the wait fails, also logs what logs
// returns, such as the output of the run the condition depends on.
func runwEventually(t *testing.T, what string, logs func() string, cond func() bool) {
	t.Helper()
	ended := false
	defer runwLogUnlessEnded(t, what, logs, &ended)
	testenv.Eventually(t, what, cond)
	ended = true
}

// runwEventuallyUntil is runwEventually that also fails at once when end.C is closed before
// cond holds, such as when the run the condition depends on has returned.
func runwEventuallyUntil(t *testing.T, what string, logs func() string, end testenv.End, cond func() bool) {
	t.Helper()
	ended := false
	defer runwLogUnlessEnded(t, what, logs, &ended)
	testenv.EventuallyUntil(t, what, cond, end)
	ended = true
}

// runwReceive is testenv.Receive that, when nothing arrives, also logs what logs returns.
func runwReceive[T any](t *testing.T, what string, logs func() string, ch <-chan T) T {
	t.Helper()
	ended := false
	defer runwLogUnlessEnded(t, what, logs, &ended)
	v := testenv.Receive(t, what, ch)
	ended = true
	return v
}

// runwLogUnlessEnded, deferred, logs what logs returns when the wait did not end (its Fatalf
// runs deferred calls on its way out).
func runwLogUnlessEnded(t *testing.T, what string, logs func() string, ended *bool) {
	if !*ended && logs != nil {
		t.Logf("while waiting for %s:\n%s", what, logs())
	}
}

// runwPoll polls cond every few milliseconds until it is true or ctx ends, and reports
// whether cond became true. Code outside the test goroutine, which must not call Fatalf,
// waits with it and a testenv.HangContext.
func runwPoll(ctx context.Context, cond func() bool) bool {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	for !cond() {
		select {
		case <-ctx.Done():
			return cond() // the process may not have been scheduled for the whole limit
		case <-tick.C:
		}
	}
	return true
}

// runwCleanupReceive waits in a t.Cleanup for a value on ch, which it puts back for later
// readers. Cleanups must not call Fatalf, so a run that never ends is reported with Errorf
// after testenv.HangLimit, which only a hung run reaches.
func runwCleanupReceive[T any](t *testing.T, what string, logs func() string, ch chan T) {
	t.Helper()
	select {
	case v := <-ch:
		ch <- v
	case <-time.After(testenv.HangLimit(t)):
		select {
		case v := <-ch: // the process may not have been scheduled for the whole limit
			ch <- v
		default:
			t.Errorf("%s did not happen before the test binary's deadline\n%s", what, runwContext(logs))
		}
	}
}

func runwContext(logs func() string) string {
	if logs == nil {
		return ""
	}
	return logs()
}

// runwOutput returns a logs func that reports stdout and stderr.
func runwOutput(stdout, stderr fmt.Stringer) func() string {
	return func() string { return fmt.Sprintf("stdout: %s\nstderr: %s", stdout, stderr) }
}

// runwHung returns a func that reports whether the test binary is about to reach its
// deadline. A keep wait that would give up after a fixed number of rounds gives up then
// instead, so a slow machine never runs out of rounds.
func runwHung(t *testing.T) func() bool {
	ctx := testenv.HangContext(t)
	return func() bool { return ctx.Err() != nil }
}
