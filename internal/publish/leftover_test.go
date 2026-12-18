//go:build unix

package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/testenv"
)

// pglSleepEnv turns the test binary into a sleeper that runs until the directory of its
// ready pipe is gone. macOS hides the environment of Apple
// platform binaries such as /bin/sleep from ps, so the test runs a copy of the test binary
// named sleep instead. Once running it writes a line to the named pipe in pglReadyEnv.
const (
	pglSleepEnv = "MILL_TEST_PGL_SLEEP"
	pglReadyEnv = "MILL_TEST_PGL_READY"
)

func init() {
	if os.Getenv(pglSleepEnv) != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv(pglReadyEnv), []byte("\n"), 0o644); err != nil {
		os.Stderr.WriteString("pgl sleep helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	// Sleep until the test's directory holding the ready file is gone, however long the
	// test takes; the test kills it earlier.
	for {
		if _, err := os.Stat(filepath.Dir(os.Getenv(pglReadyEnv))); err != nil {
			os.Exit(0)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// pglLeave returns a command that leaves a sleeper running in its own process group and
// waits until it runs. Its pid is written to <dir>/pid (see pglAssertGone).
//
// Once the sleeper is started the command forks nothing more. It used to wait in a loop that
// forked date and sleep; under load a fork failed, so the command failed with its sleeper
// running, and the gate's re-run left a second one. The wait is now a read of a named pipe,
// with shell builtins only. The sleeper holds the pipe open as fd 9 from its first fork, so
// a sleeper that dies before it is ready ends the read and fails the command.
func pglLeave(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	b, err := io.ReadAll(src)
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	testenv.WriteExecutable(t, bin, b)
	ready := filepath.Join(dir, "ready")
	if err := syscall.Mkfifo(ready, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", ready, err)
	}
	return pglSleepEnv + "=1 " + pglReadyEnv + "=" + testenv.Quote(ready) + " " +
		testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 >/dev/null 2>&1 9>" + testenv.Quote(ready) +
		" & echo $! > " + testenv.Quote(filepath.Join(dir, "pid")) + "; read -r _ < " + testenv.Quote(ready)
}

// pglAssertGone polls until the process pglLeave started no longer exists, however long a
// killed orphan takes to be collected. One still there when the test ends is killed.
func pglAssertGone(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file holds %q", raw)
	}
	t.Cleanup(func() {
		if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill process group %d: %v", pid, err)
		}
	})
	testenv.Eventually(t, "leftover process "+strconv.Itoa(pid)+" to be gone", func() bool {
		return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
	})
}

func TestPublishGateLeftoverIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, br := fixture(t)
	dir := t.TempDir()
	check := pglLeave(t, dir)
	o.Cfg.CheckCmd = check
	var out bytes.Buffer
	o.Out = &out
	br.GateSHA = "" // the gate must be re-run
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}

	if _, err := Publish(ctx, o); err != nil {
		t.Fatalf("Publish: %v\n%s", err, &out)
	}
	pglAssertGone(t, dir)
	line := "t1 publish: killed 1 leftover process(es) started by the gate: sleep\n"
	if !strings.Contains(out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, &out)
	}
	evs, err := o.Store.TaskEvents(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range evs {
		if ev.Kind == "leftover_killed" {
			got = append(got, string(ev.Data))
		}
	}
	if len(got) != 1 {
		t.Fatalf("leftover_killed events of t1 = %v, want 1", got)
	}
	var d struct {
		Role, Phase, Cmd string
		Commands         []string
	}
	if err := json.Unmarshal([]byte(got[0]), &d); err != nil {
		t.Fatal(err)
	}
	if d.Role != "gate" || d.Phase != "publish" || d.Cmd != check || len(d.Commands) != 1 || d.Commands[0] != "sleep" {
		t.Fatalf("event = %s", got[0])
	}
}

// A closed store stands for any failure to record. The leftover recorder returns no error,
// so the warning is all such a failure does to the gate.
func TestLeftoverRecordingFailureOnlyWarns(t *testing.T) {
	t.Parallel()
	o, _, _ := fixture(t)
	var out bytes.Buffer
	o.Out = &out
	if err := o.Store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := (leftovers{o: o, id: "t1", phase: "publish"}).RecordLeftovers(context.Background(), "gate",
		gate.Result{Passed: true, Commands: []gate.CmdResult{{Cmd: "check", Leftover: []string{"sleep"}}}}); err != nil {
		t.Fatalf("recording leftovers failed the gate: %v", err)
	}
	for _, want := range []string{
		"t1 publish: killed 1 leftover process(es) started by the gate: sleep\n",
		"t1 publish: warning: could not record the killed leftover processes: ",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, &out)
		}
	}
}
