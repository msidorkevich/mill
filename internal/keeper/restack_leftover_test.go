//go:build unix

package keeper

import (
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

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/testenv"
)

// krlSleepEnv turns the test binary into `sleep 300`. macOS hides the environment of Apple
// platform binaries such as /bin/sleep from ps, so the test runs a copy of the test binary
// named sleep instead. Once running it writes a line to the named pipe in krlReadyEnv.
const (
	krlSleepEnv = "MILL_TEST_KRL_SLEEP"
	krlReadyEnv = "MILL_TEST_KRL_READY"
)

func init() {
	if os.Getenv(krlSleepEnv) != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv(krlReadyEnv), []byte("\n"), 0o644); err != nil {
		os.Stderr.WriteString("krl sleep helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// krlLeave returns a command that leaves `sleep 300` running in its own process group and
// waits until it runs. Its pid is written to <dir>/pid (see krlAssertGone).
//
// Once the sleeper is started the command forks nothing more. It used to wait with
// testenv.WaitForFileScript, which forks sleep every 10ms; under load a fork can fail, so the
// command failed with its sleeper running, and the gate's re-run of the failed command left
// a second sleeper and a second leftover_killed event. The wait is now a read of a named
// pipe, with shell builtins only. The sleeper holds the pipe open as fd 9 from its first
// fork, so a sleeper that dies before it is ready ends the read and fails the command.
func krlLeave(t *testing.T, dir string) string {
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
	return krlSleepEnv + "=1 " + krlReadyEnv + "=" + testenv.Quote(ready) + " " +
		testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 >/dev/null 2>&1 9>" + testenv.Quote(ready) +
		" & echo $! > " + testenv.Quote(filepath.Join(dir, "pid")) + "; read -r _ < " + testenv.Quote(ready)
}

// krlAssertGone polls until the process krlLeave started no longer exists; a killed orphan
// may take a moment to be collected. It checks every poll until a deadline; one still there
// at the deadline is killed.
func krlAssertGone(t *testing.T, dir string, poll time.Duration) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file holds %q", raw)
	}
	deadline := time.Now().Add(2 * time.Minute)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				t.Errorf("kill process group %d: %v", pid, err)
			}
			t.Fatalf("leftover process %d is still alive", pid)
		}
		time.Sleep(poll)
	}
}

// krlPoll is how often krlAssertGone checks for the leftover process.
const krlPoll = 5 * time.Millisecond

func TestRestackLeftoverOfTheKeeperGateIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	check := krlLeave(t, dir)
	e := setup(t, check, runner.Script{})
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip) // the restack needs no agent and goes straight to the gate

	res := e.pass(t)
	if len(res.Rebased) != 1 || len(res.Blocked) != 0 || e.keeperGates(t) != 1 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	krlAssertGone(t, dir, krlPoll)
	line := taskID + " keeper: killed 1 leftover process(es) started by the gate: sleep\n"
	if !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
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
		t.Fatalf("leftover_killed events of %s = %v, want 1", taskID, got)
	}
	var d struct {
		Role, Phase, Cmd string
		Commands         []string
	}
	if err := json.Unmarshal([]byte(got[0]), &d); err != nil {
		t.Fatal(err)
	}
	if d.Role != "gate" || d.Phase != "keeper" || d.Cmd != check || len(d.Commands) != 1 || d.Commands[0] != "sleep" {
		t.Fatalf("event = %s", got[0])
	}
}
