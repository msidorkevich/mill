package gate

import (
	"testing"
	"time"
)

// hostWaitDeadline bounds every wait in the host tests for a condition to come true. It is
// long so a loaded machine does not fail a test that is still making progress; a test that
// waits on nothing finishes as soon as its condition holds.
const hostWaitDeadline = 60 * time.Second

// hostWaitPoll is how often hostWaitFor checks its condition.
const hostWaitPoll = 5 * time.Millisecond

// hostWaitFor polls cond every hostWaitPoll until it holds. If hostWaitDeadline passes
// first, the test fails and the message names what it waited for.
func hostWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(hostWaitDeadline)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", hostWaitDeadline, what)
		}
		time.Sleep(hostWaitPoll)
	}
}
