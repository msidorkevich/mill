package cli

import (
	"os"
	"os/exec"
	"testing"
)

// rcvSleepSeconds is the argument of the sleep processes these tests start: longer than any
// test binary runs, so a sleep ends only when its test kills it, however slow the machine is.
const rcvSleepSeconds = "2147483647"

// rcvIdleStdin makes cmd, a `sh -s` that reads its script from stdin, wait for commands
// until it is killed: its stdin is a pipe whose write end the test keeps open, so the shell
// never reaches the end of its script on its own. Both ends are closed when the test ends.
func rcvIdleStdin(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := w.Close(); err != nil {
			t.Errorf("close the idle shell's stdin: %v", err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("close the idle shell's stdin: %v", err)
		}
	})
	cmd.Stdin = r
}
