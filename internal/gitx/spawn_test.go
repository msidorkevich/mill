package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
)

func TestSpawnExhaustionIsToldFromAGitFailure(t *testing.T) {
	t.Parallel()
	started := &os.PathError{Op: "fork/exec", Path: "git", Err: syscall.EAGAIN}
	if !spawnExhausted(fmt.Errorf("wrapped: %w", started)) {
		t.Fatalf("EAGAIN while starting git is not reported as exhaustion")
	}
	if spawnExhausted(&os.PathError{Op: "fork/exec", Path: "git", Err: syscall.ENOENT}) {
		t.Fatalf("a missing git binary is reported as exhaustion")
	}
	if spawnExhausted(&exec.ExitError{}) || spawnExhausted(errors.New("exit status 128")) {
		t.Fatalf("a failed git run is reported as exhaustion")
	}
}

func TestNoSuchRemoteIsToldFromOtherRemoteFailures(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	_, err := RemoteURL(ctx, r, "origin")
	if err == nil || !NoSuchRemote(err) {
		t.Fatalf("RemoteURL of a missing remote = %v, want a no-such-remote error", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = RemoteURL(cancelled, r, "origin")
	if err == nil || NoSuchRemote(err) {
		t.Fatalf("RemoteURL with a cancelled context = %v, want a failure that is not no-such-remote", err)
	}
}
