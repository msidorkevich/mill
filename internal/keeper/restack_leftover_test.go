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
// named sleep instead. Once running it creates the file named in krlReadyEnv.
const (
	krlSleepEnv = "MILL_TEST_KRL_SLEEP"
	krlReadyEnv = "MILL_TEST_KRL_READY"
)

func init() {
	if os.Getenv(krlSleepEnv) != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv(krlReadyEnv), nil, 0o644); err != nil {
		os.Stderr.WriteString("krl sleep helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// krlLeave returns a command that leaves `sleep 300` running in its own process group and
// waits until it runs. Its pid is written to <dir>/pid (see krlAssertGone).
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
	return krlSleepEnv + "=1 " + krlReadyEnv + "=" + testenv.Quote(filepath.Join(dir, "ready")) + " " +
		testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 >/dev/null 2>&1 & echo $! > " +
		testenv.Quote(filepath.Join(dir, "pid")) + "; " + testenv.WaitForFileScript(dir, "ready")
}

// krlAssertGone polls until the process krlLeave started no longer exists; a killed orphan
// may take a moment to be collected. One still there at the deadline is killed.
func krlAssertGone(t *testing.T, dir string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 {
		t.Fatalf("pid file holds %q", raw)
	}
	deadline := time.Now().Add(10 * time.Second)
	for !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
		if time.Now().After(deadline) {
			if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil {
				t.Errorf("kill process group %d: %v", pid, err)
			}
			t.Fatalf("leftover process %d is still alive", pid)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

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
	krlAssertGone(t, dir)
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
