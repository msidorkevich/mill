package store

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// batchPSHook is a fake ProcessCommands: it returns cmds (or err) and records every call.
type batchPSHook struct {
	mu    sync.Mutex
	cmds  map[int]string
	err   error
	calls [][]int
}

func (h *batchPSHook) lookup(pids []int) (map[int]string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, append([]int(nil), pids...))
	if h.err != nil {
		return nil, h.err
	}
	out := map[int]string{}
	for _, p := range pids {
		if c, ok := h.cmds[p]; ok {
			out[p] = c
		}
	}
	return out, nil
}

// reset forgets the recorded calls.
func (h *batchPSHook) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = nil
}

func (h *batchPSHook) callList() [][]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]int(nil), h.calls...)
}

// batchPSStore opens a store using the default liveness check with h as its ps, and
// creates tasks ids.
func batchPSStore(t *testing.T, h *batchPSHook, ids ...string) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
		Now:             func() time.Time { return fixed },
		ProcessCommands: h.lookup,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	for _, id := range ids {
		if err := s.CreateTask(context.Background(), spec(id)); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// liveProcessArgs is the command line of the processes startLiveProcess starts.
var liveProcessArgs = []string{"cat", "/dev/stdin"}

// startLiveProcess starts `cat /dev/stdin` reading from a pipe this test holds open, so it runs
// until the test ends however slow the machine is, and kills it when the test ends.
func startLiveProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(liveProcessArgs[0], liveProcessArgs[1:]...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); cmd.Process.Kill(); cmd.Wait() })
	return cmd.Process.Pid
}

// batchPSLivePIDs starts n processes that run until the test ends, so kill -0 finds their
// pids.
func batchPSLivePIDs(t *testing.T, n int) []int {
	t.Helper()
	var pids []int
	for i := 0; i < n; i++ {
		pids = append(pids, startLiveProcess(t))
	}
	return pids
}

// batchPSDeadPID returns the pid of a process that has exited and been reaped.
func batchPSDeadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func TestParsePSCommandsReadsPaddedPidsAndCommandsWithSpaces(t *testing.T) {
	t.Parallel()
	out := "    7 /usr/local/bin/mill run --goal g1\n" +
		"12345 /bin/sh -c sleep 60  &&  echo done\n" +
		"\t 42\t/opt/mill   gate\n" +
		"  99 \n" +
		"\n"
	got, err := parsePSCommands(out)
	if err != nil {
		t.Fatalf("parsePSCommands: %v", err)
	}
	want := map[int]string{
		7:     "/usr/local/bin/mill run --goal g1",
		12345: "/bin/sh -c sleep 60  &&  echo done",
		42:    "/opt/mill   gate",
		99:    "",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("parsePSCommands = %v; want %v", got, want)
	}
}

func TestParsePSCommandsRejectsLineWithoutPid(t *testing.T) {
	t.Parallel()
	_, err := parsePSCommands("  12 mill run\nps: illegal option\n")
	if err == nil || !strings.Contains(err.Error(), "unparsable ps output") {
		t.Fatalf("err = %v; want an unparsable ps output error", err)
	}
}

func TestParsePSCommandsOfEmptyOutputIsNoProcesses(t *testing.T) {
	t.Parallel()
	got, err := parsePSCommands("")
	if err != nil || len(got) != 0 {
		t.Fatalf("parsePSCommands(\"\") = %v, %v; want empty map, nil", got, err)
	}
}

func TestPSCommandsListsLivePidsAndOmitsGoneOnes(t *testing.T) {
	t.Parallel()
	live := batchPSLivePIDs(t, 1)[0]
	dead := batchPSDeadPID(t)
	self := os.Getpid()
	got, err := psCommands([]int{live, dead, self})
	if err != nil {
		t.Fatalf("psCommands: %v", err)
	}
	if want := strings.Join(liveProcessArgs, " "); !strings.Contains(got[live], want) {
		t.Errorf("command of %d = %q; want it to run %s", live, got[live], want)
	}
	if got[self] == "" {
		t.Errorf("command of this process (%d) missing from %v", self, got)
	}
	if c, ok := got[dead]; ok {
		t.Errorf("exited pid %d listed with command %q", dead, c)
	}

	// Only gone pids: ps exits non-zero with no output, which means none run.
	got, err = psCommands([]int{dead})
	if err != nil || len(got) != 0 {
		t.Fatalf("psCommands(gone pid) = %v, %v; want empty map, nil", got, err)
	}
}
