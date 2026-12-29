package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// dcmdAlive reports whether a process with pid exists.
func dcmdAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// dcmdPid returns the pid recorded in pidfile once the whole line is written.
func dcmdPid(pidfile string) (int, bool) {
	data, err := os.ReadFile(pidfile)
	if err != nil || !strings.HasSuffix(string(data), "\n") {
		return 0, false
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	return pid, err == nil && pid > 0
}

func TestDoctorCmdTimeoutKillsBackgroundChild(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	fifo := filepath.Join(tmp, "fifo")
	pidfile := filepath.Join(tmp, "pidfile")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := "sleep 300 & echo $! > " + pidfile + "; echo started; read x < " + fifo
	cfg := "check_cmd = \"make check\"\ndoctor_cmds = [" + strconv.Quote(cmd) + "]\n"
	o := fakeEnv{tools: goodTools}.opts(toolchainRepo(t, cfg, "", ""))
	o.CmdTimeout = time.Millisecond
	// The timeout fires only when the test says so: after the command recorded its child.
	expire := make(chan time.Time, 1)
	o.CmdAfter = func(time.Duration) <-chan time.Time { return expire }
	// A test that fails before firing the timeout still ends the command.
	t.Cleanup(func() {
		select {
		case expire <- time.Now():
		default:
		}
	})

	done := make(chan struct{})
	var r Report
	go func() {
		defer close(done)
		r = Run(context.Background(), o)
	}()
	end := testenv.End{What: "doctor returned", C: done}
	var pid int
	testenv.EventuallyUntil(t, "the command to record its background child", func() bool {
		var ok bool
		pid, ok = dcmdPid(pidfile)
		return ok
	}, end)
	expire <- time.Now()
	testenv.Receive(t, "doctor to return after the timeout", done)

	c := byName(r)["toolchain"]
	if c.Status != Fail || !strings.Contains(c.Detail, "timed out after 1ms") {
		t.Fatalf("toolchain = %s (%s), want fail naming the timeout", c.Status, c.Detail)
	}
	if r.OK {
		t.Fatal("report OK with a timed-out doctor command")
	}
	testenv.Eventually(t, "the background child to be gone", func() bool { return !dcmdAlive(pid) })
}

func TestDoctorCmdKilledBySignalSaysSo(t *testing.T) {
	t.Parallel()
	cfg := "check_cmd = \"make check\"\ndoctor_cmds = [\"echo dying; kill -9 $$\"]\n"
	r := runToolchainDoctor(toolchainRepo(t, cfg, "", ""), time.Hour)
	c := byName(r)["toolchain"]
	if c.Status != Fail || !strings.Contains(c.Detail, "failed: killed by a signal: dying") {
		t.Fatalf("toolchain = %s (%s), want fail saying a signal killed the command", c.Status, c.Detail)
	}
}

func TestDoctorCmdFailureNamesExitStatus(t *testing.T) {
	t.Parallel()
	cfg := "check_cmd = \"make check\"\ndoctor_cmds = [\"echo broken; exit 3\"]\n"
	r := runToolchainDoctor(toolchainRepo(t, cfg, "", ""), time.Hour)
	c := byName(r)["toolchain"]
	if c.Status != Fail || !strings.Contains(c.Detail, "failed: exit status 3: broken") {
		t.Fatalf("toolchain = %s (%s), want fail naming the exit status and output", c.Status, c.Detail)
	}
}
