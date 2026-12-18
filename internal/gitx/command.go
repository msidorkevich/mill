package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// gracePeriod is how long a cancelled git has after SIGTERM to exit before os/exec kills it.
// Tests lower it.
var gracePeriod = 2 * time.Second

// binArgs go between Bin() and the arguments of every git command. They are empty in
// production; tests that fake git set Bin() to an interpreter and binArgs to the script, so
// the script is read and never exec'd.
var binArgs []string

// noAutoMaintenance goes before the subcommand of every git command mill runs: it switches
// off automatic gc and maintenance, which would otherwise fork and outlive the command.
var noAutoMaintenance = []string{"-c", "gc.auto=0", "-c", "maintenance.auto=false"}

// hooksOff returns the -c option that switches off every hook of the user's repository
// (post-commit, post-merge, post-checkout, pre-rebase, ...) for one git command. It is the
// only place mill sets core.hooksPath: Command puts it before the subcommand of every git
// command, except a push (commandWithHooks), whose pre-push hook may upload Git LFS objects.
func hooksOff() []string {
	return []string{"-c", "core.hooksPath=/dev/null"}
}

// Command builds a git command for Bin(). When ctx is done, git gets SIGTERM, on which it
// removes its index.lock, HEAD.lock and ref locks; a git still running gracePeriod later is
// killed. Every command starts with noAutoMaintenance, so git never forks a detached gc or
// maintenance run, and with hooksOff, so no hook of the user's repository runs in mill's
// worktrees. Callers set Dir, Env, Stdin and the outputs.
func Command(ctx context.Context, args ...string) *exec.Cmd {
	return command(ctx, append(append([]string{}, hooksOff()...), args...)...)
}

// commandWithHooks is Command without hooksOff, for push only: its pre-push hook runs.
func commandWithHooks(ctx context.Context, args ...string) *exec.Cmd {
	return command(ctx, args...)
}

func command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, Bin(), append(append(append([]string{}, binArgs...), noAutoMaintenance...), args...)...)
	cmd.Cancel = func() error {
		return cmd.Process.Signal(syscall.SIGTERM)
	}
	cmd.WaitDelay = gracePeriod
	return cmd
}

// withCtxErr returns err, wrapping ctx.Err() into it when ctx is done and err does not
// already report that, so callers can test for context.Canceled or DeadlineExceeded.
func withCtxErr(ctx context.Context, err error) error {
	cerr := ctx.Err()
	if err == nil || cerr == nil || errors.Is(err, cerr) {
		return err
	}
	return fmt.Errorf("%w (%w)", err, cerr)
}

// networkTimeout bounds every git command that talks to a remote (fetch, push, ls-remote).
// Without it, a git whose ssh child hangs (a laptop that slept) blocks its caller, and the
// git lock, for as long as the hang lasts. Tests lower it.
var networkTimeout = 5 * time.Minute

// networkContext derives the context that ends a network command after networkTimeout. Tests
// replace it to let the deadline pass at a chosen moment.
var networkContext = context.WithTimeout

// runNetwork runs git args in dir against remote under its own networkTimeout deadline,
// derived from ctx. On expiry git and its children (ssh, upload-pack) are killed and the
// error names the command, the remote and the timeout. A push runs with the repository's
// hooks (commandWithHooks), so its pre-push hook can upload Git LFS objects; every other
// command runs without them.
func runNetwork(ctx context.Context, dir, remote string, args ...string) (string, error) {
	nctx, cancel := networkContext(ctx, networkTimeout)
	defer cancel()
	build := Command
	if args[0] == "push" {
		build = commandWithHooks
	}
	cmd := build(nctx, args...)
	cmd.Dir = dir
	cmd.Env = cleanEnv()
	// git runs in its own process group so the kill reaches the children it spawned.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	started(ctx)
	stdout, stderr, err := runCaptured(cmd)
	if nctx.Err() != nil && cmd.Process != nil {
		// git is gone (it exited on SIGTERM or was killed); kill what it left behind.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	if err != nil {
		failed(ctx, dir)
		if ctx.Err() == nil && errors.Is(nctx.Err(), context.DeadlineExceeded) {
			return "", fmt.Errorf("git %s against remote %q timed out after %v and was killed: %w; check the network and run again", args[0], remote, networkTimeout, context.DeadlineExceeded)
		}
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), withCtxErr(ctx, err), strings.TrimSpace(stderr))
	}
	return strings.TrimSpace(stdout), nil
}

// runCaptured runs cmd with its stdout and stderr going to temporary files, and returns
// what it wrote. A pipe would end only when every process holding its write end had closed
// it, so a process forked at the wrong moment, or a child git left behind, would make Wait
// give up with exec.ErrWaitDelay after gracePeriod although git had exited and succeeded.
// A file has no such end: Wait returns when git does. An error to create or read the files
// is returned as err; a failed run returns what git wrote up to then.
func runCaptured(cmd *exec.Cmd) (stdout, stderr string, err error) {
	outF, err := os.CreateTemp("", "mill-git-out-*")
	if err != nil {
		return "", "", fmt.Errorf("create a file for the output of git: %w; check that the temporary directory is writable and has space", err)
	}
	defer discard(outF)
	errF, err := os.CreateTemp("", "mill-git-err-*")
	if err != nil {
		return "", "", fmt.Errorf("create a file for the errors of git: %w; check that the temporary directory is writable and has space", err)
	}
	defer discard(errF)
	cmd.Stdout, cmd.Stderr = outF, errF
	runErr := cmd.Run()
	stdout, rerr := readBack(outF)
	if rerr != nil && runErr == nil {
		return "", "", rerr
	}
	stderr, rerr = readBack(errF)
	if rerr != nil && runErr == nil {
		return "", "", rerr
	}
	return stdout, stderr, runErr
}

// discard closes and removes a file made by runCaptured. A failure leaves only an empty
// temporary file behind, which the operating system's cleanup of the temporary directory removes.
func discard(f *os.File) {
	_ = f.Close()
	_ = os.Remove(f.Name())
}

// readBack returns everything written to f, which git wrote through its own descriptor.
func readBack(f *os.File) (string, error) {
	b, err := os.ReadFile(f.Name())
	if err != nil {
		return "", fmt.Errorf("read the output of git back from %s: %w; check that the temporary directory is intact", f.Name(), err)
	}
	return string(b), nil
}
