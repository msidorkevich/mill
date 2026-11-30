package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rlSleepEnv turns the test binary into `sleep 300`. macOS hides the environment of Apple
// platform binaries such as /bin/sleep from ps, so the tests run a copy of the test binary
// named sleep instead.
const rlSleepEnv = "MILL_TEST_RL_SLEEP"

func init() {
	if os.Getenv(rlSleepEnv) != "1" {
		return
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// rlSleepBin returns a copy of the test binary named sleep.
func rlSleepBin(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	if os.Link(exe, bin) == nil {
		return bin
	}
	src, err := os.Open(exe)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	return bin
}

// rlStartMarked starts `sleep 300` (bin) as the leader of a new process group with marker in
// its environment and returns its pid and a channel closed once it has exited.
func rlStartMarked(t *testing.T, bin, marker string) (int, chan struct{}) {
	t.Helper()
	argv := append(testenv.PgrunArgv(), bin, "300")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = host.WithMarker([]string{"PATH=" + os.Getenv("PATH"), rlSleepEnv + "=1"}, marker)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	t.Cleanup(func() { syscall.Kill(-pid, syscall.SIGKILL); <-done })
	rlWaitMarked(t, marker, pid)
	return pid, done
}

// rlWaitMarked polls until pid shows up as sleep carrying marker, so the test does not race
// the helper's exec.
func rlWaitMarked(t *testing.T, marker string, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		found, err := host.MarkedProcesses(marker)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range found {
			if l.PID == pid && l.Command == "sleep" {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("process %d never appeared as sleep with marker %s: %v", pid, marker, found)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRecoveryReapsProcessesMarkedWithADeadAttemptsMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, id := recoverStore(t)
	marker := host.NewMarker("rl", t.Name())
	// No pid is recorded for the attempt: only the marker identifies its processes.
	if err := s.SetAttemptMarker(ctx, id, marker); err != nil {
		t.Fatal(err)
	}
	bin := rlSleepBin(t)
	pid, done := rlStartMarked(t, bin, marker)
	_, otherDone := rlStartMarked(t, bin, host.NewMarker("rl", t.Name(), "other"))

	var out bytes.Buffer
	if err := killLeftoverWorkers(ctx, &out, s, hostWindows{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("process carrying the attempt's marker still running")
	}
	select {
	case <-otherDone:
		t.Fatal("process with another marker was killed")
	default:
	}

	want := "t1 a2: killed 1 leftover process(es) started by the attempt: sleep\n"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("output = %q, want it to contain %q", out.String(), want)
	}

	events, err := s.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	recorded := 0
	for _, e := range events {
		if e.Kind != "leftover_killed" {
			continue
		}
		var data struct {
			N        int      `json:"n"`
			Role     string   `json:"role"`
			PIDs     []int    `json:"pids"`
			Commands []string `json:"commands"`
			Found    []string `json:"found"`
		}
		if err := json.Unmarshal(e.Data, &data); err != nil {
			t.Fatal(err)
		}
		if e.TaskID != "t1" || data.N != 2 || data.Role != "implementer" ||
			!slices.Equal(data.PIDs, []int{pid}) || !slices.Equal(data.Commands, []string{"sleep"}) ||
			!slices.Equal(data.Found, []string{"marker"}) {
			t.Fatalf("leftover_killed event = task %q %+v, want t1 n=2 implementer pids=[%d] commands=[sleep] found=[marker]", e.TaskID, data, pid)
		}
		recorded++
	}
	if recorded != 1 {
		t.Fatalf("leftover_killed events = %d, want 1", recorded)
	}
}

func TestRecoveryReapsNothingWhenNoProcessCarriesTheMarker(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, id := recoverStore(t)
	if err := s.SetAttemptMarker(ctx, id, host.NewMarker("rl", t.Name())); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := killLeftoverWorkers(ctx, &out, s, hostWindows{}); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Fatalf("output = %q, want none", out.String())
	}
	events, err := s.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if e.Kind == "leftover_killed" {
			t.Fatalf("unexpected leftover_killed event: %s", e.Data)
		}
	}
}
