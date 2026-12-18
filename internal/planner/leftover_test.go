//go:build unix

package planner

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/testenv"
)

// plReadyEnv turns the test binary into a sleeper that first creates the file it names and
// runs until that file's directory is gone.
// macOS hides the environment of Apple platform binaries such as /bin/sleep from ps, so the
// tests run a copy of the test binary named sleep instead.
const plReadyEnv = "MILL_TEST_PL_READY"

func init() {
	ready := os.Getenv(plReadyEnv)
	if ready == "" {
		return
	}
	if err := os.WriteFile(ready, nil, 0o644); err != nil {
		os.Stderr.WriteString("planner sleep helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	// Sleep until the test's directory holding the ready file is gone, however long the
	// test takes; the test kills it earlier.
	for {
		if _, err := os.Stat(filepath.Dir(ready)); err != nil {
			os.Exit(0)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// plSleepBin returns a copy of the test binary named sleep.
func plSleepBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	testenv.CopyExecutable(t, bin, exe)
	return bin
}

// plLeaveSleep returns a shell script that leaves a sleeper running in a new process group,
// writes its pid to pidFile and waits until it is up, however long that takes; the wait ends
// early only once pidFile's directory is gone.
func plLeaveSleep(bin, pidFile string) string {
	ready := pidFile + ".ready"
	return plReadyEnv + "=" + testenv.Quote(ready) + " " + testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 &\n" +
		"echo $! > " + testenv.Quote(pidFile) + "\n" +
		testenv.WaitForFileUntilGoneScript(filepath.Dir(ready), filepath.Base(ready)) + "\n"
}

// plPID reads the pid a plLeaveSleep script wrote and kills that process group at cleanup if
// it is still there.
func plPID(t *testing.T, pidFile string) int {
	t.Helper()
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file holds %q", data)
	}
	t.Cleanup(func() {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill process group %d: %v", pid, err)
		}
	})
	return pid
}

func plWaitGone(t *testing.T, pid int) {
	t.Helper()
	testenv.Eventually(t, "leftover process "+strconv.Itoa(pid)+" to be gone", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

func plOptions(t *testing.T, f *runner.Fake, log io.Writer) Options {
	o := options(t, f)
	o.Env = []string{"PATH=/usr/bin:/bin"}
	o.Log = log
	// The grace only decides when SIGKILL follows SIGTERM: a leftover is killed and logged
	// however late either signal lands.
	o.ReapGrace, o.ReapPoll = 500*time.Millisecond, 5*time.Millisecond
	return o
}

const plKilledLine = "planner: killed 1 leftover process(es) started by the planner: sleep\n"

func TestPlannerLeftoverProcessIsKilledAndUnrelatedOneSurvives(t *testing.T) {
	t.Parallel()
	bin := plSleepBin(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")

	ready := filepath.Join(dir, "unrelated.ready")
	unrelated := exec.Command(bin, "300")
	unrelated.Env = []string{plReadyEnv + "=" + ready}
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = unrelated.Wait() // only whether it exited matters
		close(exited)
	}()
	t.Cleanup(func() {
		if err := unrelated.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill unrelated process: %v", err)
		}
		<-exited
	})
	testenv.Eventually(t, "the unrelated process to become ready", func() bool {
		_, err := os.Stat(ready)
		return err == nil
	})

	s := step(validPlan, 0.25)
	s.Shell = plLeaveSleep(bin, pidFile)
	var log bytes.Buffer
	o := plOptions(t, runner.NewFake(runner.Script{runner.RolePlanner: {s}}), &log)
	if _, err := Generate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	plWaitGone(t, plPID(t, pidFile))
	select {
	case <-exited:
		t.Error("the unrelated process was killed")
	default:
	}
	if got := log.String(); got != plKilledLine {
		t.Errorf("log = %q, want %q", got, plKilledLine)
	}
}

func TestPlannerLeftoverProcessIsKilledAfterAFailedRun(t *testing.T) {
	t.Parallel()
	bin := plSleepBin(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	s := step(validPlan, 0.25)
	s.Shell = plLeaveSleep(bin, pidFile) + "exit 3\n"
	var log bytes.Buffer
	o := plOptions(t, runner.NewFake(runner.Script{runner.RolePlanner: {s}}), &log)
	if _, err := Generate(context.Background(), o); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Fatalf("Generate error = %v, want the failed shell step", err)
	}
	plWaitGone(t, plPID(t, pidFile))
	if got := log.String(); got != plKilledLine {
		t.Errorf("log = %q, want %q", got, plKilledLine)
	}
}

func TestPlannerLeftoverMarkerDiffersPerRunAndNothingIsLoggedWithoutLeftovers(t *testing.T) {
	t.Parallel()
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(invalidPlan, 0.5), step(validPlan, 0.25)}})
	var log bytes.Buffer
	if _, err := Generate(context.Background(), plOptions(t, f, &log)); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls", len(calls))
	}
	if a, b := calls[0].Env[len(calls[0].Env)-1], calls[1].Env[len(calls[1].Env)-1]; a == b {
		t.Errorf("both runs got the marker %q", a)
	}
	if log.Len() != 0 {
		t.Errorf("log = %q, want nothing", log.String())
	}
}
