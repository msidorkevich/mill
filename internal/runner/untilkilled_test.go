package runner

import (
	"fmt"
	"testing"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// untilTestEnds returns a shell snippet that never ends by itself: it waits for a file nobody
// creates, and gives up only once a temporary directory of the test is removed, after the
// test. A call that returns while its shell is in the snippet therefore had the shell killed,
// however long the machine took.
func untilTestEnds(t *testing.T) string {
	t.Helper()
	return testenv.WaitForFileUntilGoneScript(t.TempDir(), "never")
}

// blockUntilKilled returns the tail of a fake agent that starts a background child and then
// blocks, both in untilTestEnds. Neither ends by itself, so a run that returns had the agent
// killed, and requireGroupGone shows the kill reached the child too.
func blockUntilKilled(t *testing.T) string {
	t.Helper()
	wait := untilTestEnds(t)
	return "(" + wait + ") >/dev/null 2>&1 &\n" + wait
}

// requireGroupGone waits until the process group the agent led (its pid, reported to
// OnStart) has no live process left.
func requireGroupGone(t *testing.T, pgid int) {
	t.Helper()
	if pgid <= 0 {
		t.Fatalf("OnStart reported pid %d, want the agent's pid", pgid)
	}
	var listErr error
	testenv.Eventually(t, fmt.Sprintf("the agent's process group %d to be gone", pgid), func() bool {
		procs, err := host.ListGroupProcesses([]int{pgid})
		if err != nil && listErr == nil {
			listErr = err
			t.Logf("list process group %d: %v", pgid, err)
		}
		return err == nil && len(procs) == 0
	})
}
