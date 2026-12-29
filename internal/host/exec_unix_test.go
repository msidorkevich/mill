//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func run(t *testing.T, ctx context.Context, spec ProcSpec) (Handle, Exit) {
	t.Helper()
	h, err := NewExec().Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	ex, err := h.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	return h, ex
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestExecCapturesOutputAndExitCode(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, errp := filepath.Join(dir, "logs", "out"), filepath.Join(dir, "logs", "err")
	_, ex := run(t, context.Background(), ProcSpec{
		Argv:       []string{"/bin/sh", "-c", "echo hello; echo oops >&2; exit 3"},
		Dir:        dir,
		StdoutPath: out,
		StderrPath: errp,
	})
	if ex.Code != 3 || ex.Signaled {
		t.Fatalf("exit = %+v, want code 3", ex)
	}
	if got := read(t, out); got != "hello\n" {
		t.Fatalf("stdout = %q", got)
	}
	if got := read(t, errp); got != "oops\n" {
		t.Fatalf("stderr = %q", got)
	}
}

func TestExecRunsInDir(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out")
	run(t, context.Background(), ProcSpec{Argv: []string{"/bin/pwd"}, Dir: dir, StdoutPath: out})
	if got := strings.TrimSpace(read(t, out)); got != dir {
		t.Fatalf("pwd = %q, want %q", got, dir)
	}
}

func TestExecStdin(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	in, out := filepath.Join(dir, "in"), filepath.Join(dir, "out")
	if err := os.WriteFile(in, []byte("prompt text"), 0o644); err != nil {
		t.Fatal(err)
	}
	run(t, context.Background(), ProcSpec{Argv: []string{"/bin/cat"}, StdinPath: in, StdoutPath: out})
	if got := read(t, out); got != "prompt text" {
		t.Fatalf("stdout = %q", got)
	}
}

func TestExecDoesNotInheritEnvironment(t *testing.T) {
	t.Parallel()
	// The environment the allowlist filters, as if mill had been started with a secret.
	environ := append(withoutKeys(os.Environ(), "JAVA_HOME", "GRADLE_USER_HOME"),
		"MILL_TEST_SECRET=s3cret", "JAVA_HOME=/opt/test-jdk", "GRADLE_USER_HOME=/opt/test-gradle-home")
	dir := t.TempDir()

	// nil Env means an empty environment.
	out := filepath.Join(dir, "nil-env")
	run(t, context.Background(), ProcSpec{Argv: []string{"/usr/bin/env"}, StdoutPath: out})
	if got := read(t, out); got != "" {
		t.Fatalf("nil Env leaked variables: %q", got)
	}

	// The default allowlist keeps PATH but drops the secret.
	out = filepath.Join(dir, "allow-env")
	run(t, context.Background(), ProcSpec{Argv: []string{"/usr/bin/env"}, Env: AllowEnv(environ, DefaultEnvAllow), StdoutPath: out})
	got := read(t, out)
	if strings.Contains(got, "MILL_TEST_SECRET") {
		t.Fatalf("secret leaked through WorkerEnv: %q", got)
	}
	if !strings.Contains(got, "PATH=") {
		t.Fatalf("PATH missing from WorkerEnv: %q", got)
	}
	for _, k := range []string{"JAVA_HOME=", "GRADLE_USER_HOME="} {
		if strings.Contains(got, k) {
			t.Fatalf("%s passed without env_allow naming it: %q", strings.TrimSuffix(k, "="), got)
		}
	}

	// Explicit extra keys, as env_allow names them, are passed through.
	out = filepath.Join(dir, "extra-env")
	run(t, context.Background(), ProcSpec{Argv: []string{"/usr/bin/env"}, Env: AllowEnv(environ, append(append([]string{}, DefaultEnvAllow...), "MILL_TEST_SECRET", "JAVA_HOME")), StdoutPath: out})
	got = read(t, out)
	for _, kv := range []string{"MILL_TEST_SECRET=s3cret\n", "JAVA_HOME=/opt/test-jdk\n"} {
		if !strings.Contains(got, kv) {
			t.Fatalf("extra allowlisted %s not passed: %q", strings.TrimSpace(kv), got)
		}
	}
}

// withoutKeys returns environ without the entries for keys.
func withoutKeys(environ []string, keys ...string) []string {
	var out []string
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(keys, k) {
			out = append(out, kv)
		}
	}
	return out
}

func TestDefaultEnvAllowDropsToolchainVariables(t *testing.T) {
	t.Parallel()
	environ := []string{"PATH=/bin", "JAVA_HOME=/jdk", "GRADLE_USER_HOME=/gh", "SECRET=x"}
	if got, want := AllowEnv(environ, DefaultEnvAllow), []string{"PATH=/bin"}; !slices.Equal(got, want) {
		t.Fatalf("AllowEnv with DefaultEnvAllow = %v, want %v", got, want)
	}
	// env_allow adds variables on top of the defaults.
	allow := append(append([]string{}, DefaultEnvAllow...), "JAVA_HOME", "GRADLE_USER_HOME")
	if got, want := AllowEnv(environ, allow), []string{"PATH=/bin", "JAVA_HOME=/jdk", "GRADLE_USER_HOME=/gh"}; !slices.Equal(got, want) {
		t.Fatalf("AllowEnv with DefaultEnvAllow and JAVA_HOME, GRADLE_USER_HOME = %v, want %v", got, want)
	}
}

func TestAllowEnv(t *testing.T) {
	t.Parallel()
	got := AllowEnv([]string{"A=1", "B=2", "C=3=x", "MALFORMED"}, []string{"C", "A", "MALFORMED"})
	want := []string{"A=1", "C=3=x"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("AllowEnv = %v, want %v", got, want)
	}
}

// Kill must stop the process and the children it started.
func TestExecKillStopsProcessGroup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	h, err := NewExec().Start(context.Background(), ProcSpec{
		Argv: []string{"/bin/sh", "-c", "sleep " + sleepUntilKilled + " & echo $! > " + pidFile + "; wait"},
	})
	if err != nil {
		t.Fatal(err)
	}
	childPID := waitForPID(t, pidFile)

	if err := h.Kill(); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	ex, err := h.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if !ex.Signaled {
		t.Fatalf("exit = %+v, want signaled", ex)
	}
	waitGone(t, childPID)
}

func TestExecContextCancelKills(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	h, err := NewExec().Start(ctx, ProcSpec{Argv: []string{"/bin/sleep", sleepUntilKilled}})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	ex, err := h.Wait()
	if err != nil {
		t.Fatal(err)
	}
	// The process lives until it is killed, so a signaled exit is the cancel's doing.
	if !ex.Signaled {
		t.Fatalf("exit = %+v, want signaled", ex)
	}
}

func TestExecStartErrors(t *testing.T) {
	t.Parallel()
	if _, err := NewExec().Start(context.Background(), ProcSpec{}); err == nil {
		t.Fatal("empty argv accepted")
	}
	if _, err := NewExec().Start(context.Background(), ProcSpec{Argv: []string{"/nonexistent/binary"}}); err == nil {
		t.Fatal("missing binary accepted")
	}
	if _, err := NewExec().Start(context.Background(), ProcSpec{Argv: []string{"/bin/true"}, StdinPath: "/nonexistent/in"}); err == nil {
		t.Fatal("missing stdin file accepted")
	}
}

func waitForPID(t *testing.T, p string) int {
	t.Helper()
	var pid int
	testenv.Eventually(t, "the child to write its pid to "+p, func() bool {
		b, err := os.ReadFile(p)
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	return pid
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	testenv.Eventually(t, fmt.Sprintf("child process %d to be gone after Kill", pid), func() bool {
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			return true
		}
		state, _, err := procState(pid)
		switch {
		case errors.Is(err, errProcGone):
			return true
		case err != nil:
			t.Fatalf("process %d still exists and its state cannot be read: %v", pid, err)
		case strings.HasPrefix(state, "Z"):
			// A zombie has stopped running; it stays listed until its parent reaps it. After
			// the group is killed the parent is the reaper that adopted the orphan, which may
			// take a moment on a loaded machine, so a zombie is not a failure.
			return true
		}
		return false
	})
}

func TestProcessInfoAndKillGroup(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", sleepUntilKilled)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	defer func() { cmd.Process.Kill(); <-exited }()

	pgid, command, alive, err := ProcessInfo(pid)
	if err != nil || !alive || pgid != pid || !strings.Contains(command, "sleep "+sleepUntilKilled) {
		t.Fatalf("ProcessInfo = %d %q %v %v", pgid, command, alive, err)
	}
	if err := KillGroup(pgid); err != nil {
		t.Fatal(err)
	}
	testenv.Receive(t, "the exit of the process KillGroup signalled", exited)
	if _, _, alive, err := ProcessInfo(pid); err != nil || alive {
		t.Fatalf("ProcessInfo after kill: alive=%v err=%v", alive, err)
	}
}

func TestProcessInfoMissingPidIsNotAlive(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, _, alive, err := ProcessInfo(cmd.Process.Pid); err != nil || alive {
		t.Fatalf("alive=%v err=%v, want not alive and no error", alive, err)
	}
}

func TestProcessCwdReportsWorkingDirectory(t *testing.T) {
	t.Parallel()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", sleepUntilKilled)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	got, err := ProcessCwd(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ = filepath.EvalSymlinks(got); got != dir {
		t.Fatalf("ProcessCwd = %q, want %q", got, dir)
	}

	gone := exec.Command("true")
	if err := gone.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := ProcessCwd(gone.Process.Pid); err == nil {
		t.Fatal("ProcessCwd of a missing pid succeeded")
	}
}

// startExec starts spec on the exec host and returns its handle.
func startExec(t *testing.T, spec ProcSpec) *execHandle {
	t.Helper()
	h, err := NewExec().Start(context.Background(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	return h.(*execHandle)
}

// Wait must not signal the group of a process that left nothing behind: its id may already
// belong to another process.
func TestExecWaitDoesNotSignalEmptyGroup(t *testing.T) {
	t.Parallel()
	h := startExec(t, ProcSpec{Argv: []string{"/bin/sh", "-c", "exit 0"}})
	var signalled []int
	h.kill = func(pgid int) error {
		signalled = append(signalled, pgid)
		return syscall.EPERM
	}
	ex, err := h.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex.Code != 0 || ex.Signaled {
		t.Fatalf("exit = %+v, want code 0", ex)
	}
	if len(signalled) != 0 {
		t.Fatalf("signalled groups %v, want none", signalled)
	}
}

// A group that is gone by the time Wait signals it (ESRCH) is not an error.
func TestExecWaitTreatsGoneGroupAsNoError(t *testing.T) {
	t.Parallel()
	h := startExec(t, ProcSpec{Argv: []string{"/bin/sh", "-c", "exit 0"}})
	signalled := 0
	h.members = func(pgid int) ([]GroupProcess, error) { return []GroupProcess{{PID: pgid, PGID: pgid}}, nil }
	h.kill = func(pgid int) error {
		signalled++
		return KillGroup(pgid)
	}
	if _, err := h.Wait(); err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if signalled != 1 {
		t.Fatalf("signalled %d times, want once", signalled)
	}
}

// Wait must still kill a child the process left running in its group.
func TestExecWaitKillsChildLeftInGroup(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	h := startExec(t, ProcSpec{Argv: []string{"/bin/sh", "-c", "sleep " + sleepUntilKilled + " & echo $! > " + pidFile}})
	ex, err := h.Wait()
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if ex.Code != 0 || ex.Signaled {
		t.Fatalf("exit = %+v, want code 0", ex)
	}
	waitGone(t, waitForPID(t, pidFile))
}

// A real failure to signal a group that still has members is returned with the exit.
func TestExecWaitReturnsGroupSignalError(t *testing.T) {
	t.Parallel()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	h := startExec(t, ProcSpec{Argv: []string{"/bin/sh", "-c", "sleep " + sleepUntilKilled + " & echo $! > " + pidFile}})
	pgid := h.PID()
	t.Cleanup(func() {
		if err := KillGroup(pgid); err != nil {
			t.Errorf("clean up process group %d: %v", pgid, err)
		}
	})
	h.kill = func(int) error { return syscall.EPERM }
	ex, err := h.Wait()
	if !errors.Is(err, syscall.EPERM) || !strings.Contains(err.Error(), "process group") {
		t.Fatalf("Wait error = %v, want the EPERM of the group signal", err)
	}
	if ex.Code != 0 || ex.Signaled {
		t.Fatalf("exit = %+v, want code 0", ex)
	}
}
