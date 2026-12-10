package cli

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// kawProc starts a process whose command line runs `mill <command> --watch` as the store's
// liveness check reads it, and returns its pid; it is killed when the test ends.
func kawProc(t *testing.T, command string) int {
	t.Helper()
	// sh -s reads the script from stdin, so command is the first non-flag argument.
	cmd := exec.Command("sh", "-s", command, "--watch")
	cmd.Stdin = strings.NewReader("sleep 60 & wait\n")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil {
			t.Errorf("kill the watch process: %v", err)
		}
		_ = cmd.Wait() // killed: the exit error is expected
	})
	return cmd.Process.Pid
}

// kawCheck records a live watch of goal (every goal when "") by `mill <command>` in root's
// repository and checks that `mill keep --watch` exits 0 at once naming it, without a pass or
// a watch record of its own.
func kawCheck(t *testing.T, command, goal string) {
	t.Helper()
	root := needsRepo(t) // g1/b is published
	pid := kawProc(t, command)
	s := openTestStore(t, root)
	c := store.Claimer{Owner: "kaw-" + command, PID: pid, Command: command, Executable: "sh"}
	if _, err := s.StartKeeperWatch(context.Background(), c, needsStateRoot(t, root), goal, time.Now()); err != nil {
		t.Fatal(err)
	}
	ws, err := s.KeeperWatches(context.Background())
	if err != nil || len(ws) != 1 || !ws[0].Live {
		t.Fatalf("watches = %+v, %v; want one live watch", ws, err)
	}
	stop := func(context.Context, time.Duration) bool { return false }
	r := rwRun(t, context.Background(), root, stop, "keep", "--watch")
	want := fmt.Sprintf("already watched by mill %s (pid %d)\n", command, pid)
	if r.code != ExitOK || r.stdout != want {
		t.Fatalf("keep --watch = %+v, want exit 0 and stdout %q", r, want)
	}
	if strings.Contains(r.stdout+r.stderr, "Goal g1") {
		t.Errorf("keep --watch ran a pass: %+v", r)
	}
	ws, err = s.KeeperWatches(context.Background())
	if err != nil || len(ws) != 1 || ws[0].PID != pid {
		t.Errorf("watches after keep --watch = %+v, %v; want only the recorded one", ws, err)
	}
}

func TestKeepWatchAlreadyWatchedByRepoWideWatchExitsAtOnce(t *testing.T) {
	t.Parallel()
	kawCheck(t, "keep", "")
}

func TestKeepWatchAlreadyWatchedByRunWatchExitsAtOnce(t *testing.T) {
	t.Parallel()
	kawCheck(t, "run", "g1")
}
