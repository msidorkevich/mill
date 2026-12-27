//go:build unix

package planner

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/testenv"
)

// plgSyncBuffer is a log writer safe for the group watch's goroutine.
type plgSyncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *plgSyncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *plgSyncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// plgLeaveSleep returns a shell script that leaves a sleeper (a copy of the test binary,
// bin) running in a new process group, writes its pid to pidFile and waits until the planner
// has seen that group: until readyDir holds a file named after the pid, the group id. The
// sleeper keeps the attempt marker in its environment, as the group reap kills only
// processes it can show belong to the attempt. The wait has no limit, as the planner may
// sample late on a loaded machine; like testenv.WaitForFileUntilGoneScript it ends early
// only once readyDir is gone. The file name is the sleeper's pid, known only to the script,
// so the helper cannot build the loop. The script then also waits for the sleeper's ready
// file, which it creates only after the pgrun helper (the test binary) has made the group
// and exec'd it: a group seen before that exec would be reaped under the helper's name.
func plgLeaveSleep(bin, pidFile, readyDir string) string {
	dir := testenv.Quote(readyDir)
	return plReadyEnv + "=" + testenv.Quote(pidFile+".ready") + " " + testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 &\n" +
		"plg_pid=$!\n" +
		"echo $plg_pid > " + testenv.Quote(pidFile) + "\n" +
		"while [ ! -e " + dir + "/$plg_pid ]; do if [ ! -d " + dir + " ]; then exit 1; fi; sleep 0.01; done\n" +
		testenv.WaitForFileUntilGoneScript(filepath.Dir(pidFile), filepath.Base(pidFile)+".ready") + "\n"
}

// plgOptions returns options with millisecond sampling whose group hook creates a file in
// readyDir named after each group seen.
func plgOptions(t *testing.T, f *runner.Fake, log *plgSyncBuffer, readyDir string) Options {
	o := plOptions(t, f, log)
	o.GroupSampleInterval = 5 * time.Millisecond
	o.onGroupSeen = func(pgid int) {
		if err := os.WriteFile(filepath.Join(readyDir, strconv.Itoa(pgid)), nil, 0o644); err != nil {
			t.Errorf("write ready file: %v", err)
		}
	}
	return o
}

// plgUnrelatedSleeper starts /bin/sleep 86400 in its own process group outside the planner and
// returns a channel closed when it exits.
func plgUnrelatedSleeper(t *testing.T) <-chan struct{} {
	t.Helper()
	cmd := exec.Command("/bin/sleep", "86400")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait() // only whether it exited matters
		close(exited)
	}()
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill unrelated process: %v", err)
		}
		<-exited
	})
	return exited
}

func TestPlannerKillsLeftoverInNewProcessGroupAndSparesUnrelatedOne(t *testing.T) {
	t.Parallel()
	exited := plgUnrelatedSleeper(t)
	dir := t.TempDir()
	pidFile, ready := filepath.Join(dir, "pid"), t.TempDir()
	s := step(validPlan, 0.25)
	s.Shell = plgLeaveSleep(plSleepBin(t), pidFile, ready)
	var log plgSyncBuffer
	o := plgOptions(t, runner.NewFake(runner.Script{runner.RolePlanner: {s}}), &log, ready)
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

func TestPlannerMergesMarkerAndGroupLeftoversIntoOneLine(t *testing.T) {
	t.Parallel()
	bin := plSleepBin(t)
	dir := t.TempDir()
	markedPID, groupPID, ready := filepath.Join(dir, "marked"), filepath.Join(dir, "group"), t.TempDir()
	s := step(validPlan, 0.25)
	// The first sleeper is found by its marker, the second only by its process group.
	s.Shell = plLeaveSleep(bin, markedPID) + plgLeaveSleep(bin, groupPID, ready)
	var log plgSyncBuffer
	o := plgOptions(t, runner.NewFake(runner.Script{runner.RolePlanner: {s}}), &log, ready)
	if _, err := Generate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	plWaitGone(t, plPID(t, markedPID))
	plWaitGone(t, plPID(t, groupPID))
	want := "planner: killed 2 leftover process(es) started by the planner: sleep\n"
	if got := log.String(); got != want {
		t.Errorf("log = %q, want %q", got, want)
	}
}

func TestPlannerLeftoverGroupSamplingAndReapingFailuresOnlyWarn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile, ready := filepath.Join(dir, "pid"), t.TempDir()
	s := step(validPlan, 0.25)
	s.Shell = plgLeaveSleep(plSleepBin(t), pidFile, ready)
	var log plgSyncBuffer
	o := plgOptions(t, runner.NewFake(runner.Script{runner.RolePlanner: {s}}), &log, ready)
	o.startGroupWatch = func(pid int, interval time.Duration, onGroup func(int, time.Time), onErr func(error)) *host.GroupWatch {
		onErr(errors.New("ps failed"))
		return host.StartGroupWatch(pid, interval, onGroup, onErr)
	}
	o.reapGroups = func([]int, time.Time, string, int, time.Duration, time.Duration) ([]host.Leftover, error) {
		return nil, errors.New("reap failed")
	}
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatalf("Generate error = %v, want the failures to only warn", err)
	}
	if res.Plan.Goal == "" {
		t.Error("no plan returned")
	}
	plPID(t, pidFile) // kills the sleeper at cleanup if the marker reap missed it
	got := log.String()
	for _, want := range []string{
		"planner: warning: could not sample the planner's process groups: ps failed\n",
		"planner: warning: could not check the planner's process groups for leftover processes: reap failed; stop them by hand\n",
	} {
		if strings.Count(got, want) != 1 {
			t.Errorf("log = %q, want %q once", got, want)
		}
	}
}

func TestPlannerGroupReapGetsTheRunMarkerAndAgentPID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pidFile, ready := filepath.Join(dir, "pid"), t.TempDir()
	s := step(validPlan, 0.25)
	s.Shell = plgLeaveSleep(plSleepBin(t), pidFile, ready)
	var log plgSyncBuffer
	f := runner.NewFake(runner.Script{runner.RolePlanner: {s}})
	o := plgOptions(t, f, &log, ready)
	var mu sync.Mutex
	var rootPIDs []int
	o.startGroupWatch = func(pid int, interval time.Duration, onGroup func(int, time.Time), onErr func(error)) *host.GroupWatch {
		mu.Lock()
		rootPIDs = append(rootPIDs, pid)
		mu.Unlock()
		return host.StartGroupWatch(pid, interval, onGroup, onErr)
	}
	var gotMarker string
	var gotRoot int
	o.reapGroups = func(_ []int, _ time.Time, marker string, rootPID int, _, _ time.Duration) ([]host.Leftover, error) {
		gotMarker, gotRoot = marker, rootPID
		return nil, nil
	}
	if _, err := Generate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	plPID(t, pidFile) // the stubbed reap leaves the sleeper; cleanup kills it
	mu.Lock()
	defer mu.Unlock()
	if len(rootPIDs) != 1 || gotRoot != rootPIDs[0] || gotRoot <= 0 {
		t.Errorf("reap root pid = %d, watch started on %v, want the same positive pid", gotRoot, rootPIDs)
	}
	calls := f.Calls()
	if len(calls) != 1 {
		t.Fatalf("%d runner calls, want 1", len(calls))
	}
	wantMarker := strings.TrimPrefix(calls[0].Env[len(calls[0].Env)-1], host.AttemptEnv+"=")
	if wantMarker == "" || gotMarker != wantMarker {
		t.Errorf("reap marker = %q, want the marker the agent ran with, %q", gotMarker, wantMarker)
	}
}
