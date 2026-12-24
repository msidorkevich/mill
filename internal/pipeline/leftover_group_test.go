//go:build unix

package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// lgShell returns a Shell step that starts /bin/sleep 300 as the leader of a new process
// group, writes its pid to dir/pid and loops, with no time limit, until dir/ready exists. The sleeper runs
// without the attempt marker in its environment, so on every platform only the group
// sampling can find it.
func lgShell(dir string) string {
	return testenv.PgrunPrefix() + " env -u " + host.AttemptEnv + " /bin/sleep 300 >/dev/null 2>&1 & echo $! > " +
		testenv.Quote(filepath.Join(dir, "pid")) + "; " + testenv.WaitForFileUntilGoneScript(dir, "ready")
}

// lgPoll waits until cond holds, checking it every few milliseconds, or until ctx ends. It
// reports whether cond held. It is for goroutines other than the test's, which cannot use
// testenv.Eventually; ctx is a testenv.HangContext.
func lgPoll(ctx context.Context, cond func() bool) bool {
	for !cond() {
		select {
		case <-ctx.Done():
			return cond()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return true
}

// lgReadPid waits for dir/pid to hold a pid, until ctx ends. It returns 0 when it does not.
func lgReadPid(ctx context.Context, dir string) int {
	pid := 0
	lgPoll(ctx, func() bool {
		if b, err := os.ReadFile(filepath.Join(dir, "pid")); err == nil && strings.HasSuffix(string(b), "\n") {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				pid = n
				return true
			}
		}
		return false
	})
	return pid
}

// lgKillOnCleanup kills the process recorded in dir/pid, if any, when the test ends.
func lgKillOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() {
		b, err := os.ReadFile(filepath.Join(dir, "pid"))
		if err != nil {
			return // the shell step never started the sleeper
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 1 {
			return
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill the sleeper %d: %v", pid, err)
		}
	})
}

// lo2RunsSleep waits for process pid, the leader of its group, to be /bin/sleep, until ctx
// ends. It reports whether it is.
func lo2RunsSleep(ctx context.Context, pid int) bool {
	return lgPoll(ctx, func() bool {
		procs, err := host.ListGroupProcesses([]int{pid})
		return err == nil && slices.ContainsFunc(procs, func(p host.GroupProcess) bool { return p.PID == pid && p.Command == "sleep" })
	})
}

// lgUnmarkedShell is lgShell with a copy of the test binary named sleep (loSleepBin) as the
// sleeper, so its environment is readable on every platform and shows no marker: it stands
// for an unrelated process that took over a group id of the attempt.
func lgUnmarkedShell(t *testing.T, dir string) string {
	t.Helper()
	return testenv.PgrunPrefix() + " env -u " + host.AttemptEnv + " " + loSleepEnv + "=1 " + testenv.Quote(loSleepBin(t)) +
		" 300 >/dev/null 2>&1 & echo $! > " + testenv.Quote(filepath.Join(dir, "pid")) + "; " +
		testenv.WaitForFileUntilGoneScript(dir, "ready")
}

// A process in a sampled group whose environment shows no marker is not the attempt's: its
// group id may have been recycled. The group reap leaves it alone and leftover_killed does
// not list it.
func TestAttemptUnrelatedProcessInASampledGroupSurvives(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lgKillOnCleanup(t, dir)
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {loImpl(lgUnmarkedShell(t, dir))},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.p.GroupSampleInterval = 5 * time.Millisecond
	hang := testenv.HangContext(t)
	e.p.onGroupSeen = func(pgid int) {
		// pgrun execs the sleeper in place, so its pid is the group id. The worker goes on
		// only once the sampled group runs the sleeper.
		if pid := lgReadPid(hang, dir); pid != 0 && pid == pgid && lo2RunsSleep(hang, pid) {
			if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644); err != nil {
				t.Errorf("write the ready file: %v", err)
			}
		}
	}
	e.task(t, "lg-unrelated")
	if out := e.run(t, "lg-unrelated"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	pid := loPid(t, dir)
	as, err := e.p.Store.Attempts(context.Background(), "lg-unrelated")
	if err != nil {
		t.Fatal(err)
	}
	if len(as) == 0 {
		t.Fatal("no attempts recorded")
	}
	groups, _, err := e.p.Store.AttemptGroups(context.Background(), as[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(groups, pid) {
		t.Fatalf("attempt_groups of a1 = %v, want the sleeper's group %d", groups, pid)
	}
	if err := syscall.Kill(pid, 0); err != nil {
		t.Fatalf("the unmarked process %d in a sampled group was killed: %v\n%s", pid, err, e.out)
	}
	for _, ev := range e.events(t, "lg-unrelated", "leftover_killed") {
		pids, _ := ev["pids"].([]any)
		if slices.Contains(pids, any(float64(pid))) {
			b, _ := json.Marshal(ev)
			t.Fatalf("leftover_killed event = %s lists the unmarked process %d", b, pid)
		}
	}
}

func TestAttemptGroupReapGetsTheAttemptsMarkerAndWorkerPid(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lgKillOnCleanup(t, dir)
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {loImpl(lgShell(dir))},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.p.GroupSampleInterval = 5 * time.Millisecond
	e.p.onGroupSeen = func(int) {
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644); err != nil {
			t.Errorf("write the ready file: %v", err)
		}
	}
	e.p.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) { return nil, nil }
	type call struct {
		marker string
		root   int
	}
	var calls []call
	e.p.reapGroups = func(_ []int, _ time.Time, marker string, rootPID int, _, _ time.Duration) ([]host.Leftover, error) {
		calls = append(calls, call{marker, rootPID})
		return nil, nil
	}
	e.task(t, "lg-args")
	if out := e.run(t, "lg-args"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	as, err := e.p.Store.Attempts(context.Background(), "lg-args")
	if err != nil {
		t.Fatal(err)
	}
	if len(as) == 0 || len(calls) == 0 {
		t.Fatalf("attempts = %+v, group reap calls = %+v, want both", as, calls)
	}
	if as[0].Marker == "" || as[0].PID == 0 {
		t.Fatalf("attempt a1 = %+v, want a marker and a worker pid", as[0])
	}
	if want := (call{as[0].Marker, as[0].PID}); calls[0] != want {
		t.Fatalf("group reap of a1 got %+v, want marker %q and worker pid %d", calls[0], want.marker, want.root)
	}
}

// TestAttemptGroupSampleFailureIsOneWarning puts a ps first on PATH that fails the listing of
// process groups and passes every other call to the real ps. The failing listing creates a
// file the implementer waits for, so the worker runs until the sampler has failed at least
// once. It changes PATH, so it does not run in parallel.
func TestAttemptGroupSampleFailureIsOneWarning(t *testing.T) {
	realPS, err := exec.LookPath("ps")
	if err != nil {
		t.Skip("ps not installed")
	}
	bin, barrier := t.TempDir(), t.TempDir()
	script := "#!/bin/sh\nif [ \"$2\" = pid=,ppid=,pgid=,uid= ]; then : > " + testenv.Quote(filepath.Join(barrier, "sampled")) +
		"; echo 'ps broke' >&2; exit 1; fi\nexec " + testenv.Quote(realPS) + " \"$@\"\n"
	testenv.WriteExecutable(t, filepath.Join(bin, "ps"), []byte(script))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {loImpl(testenv.WaitForFileUntilGoneScript(barrier, "sampled"))},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.p.GroupSampleInterval = time.Millisecond
	e.task(t, "lg-sample")
	if out := e.run(t, "lg-sample"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	prefix := "lg-sample a1: warning: could not sample the worker's process groups: "
	if n := strings.Count(e.out.String(), prefix); n != 1 {
		t.Fatalf("log has %d lines starting %q, want 1:\n%s", n, prefix, e.out)
	}
	if st := e.attemptStatuses(t, "lg-sample"); len(st) == 0 || st[0] != "implementer:ok" {
		t.Fatalf("attempt statuses = %v, want the first ok\n%s", st, e.out)
	}
}

func TestAttemptMarkerReapRunsBeforeGroupReapInOneLineAndEvent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lgKillOnCleanup(t, dir)
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {loImpl(lgShell(dir))},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.p.GroupSampleInterval = 5 * time.Millisecond
	e.p.onGroupSeen = func(int) {
		if err := os.WriteFile(filepath.Join(dir, "ready"), nil, 0o644); err != nil {
			t.Errorf("write the ready file: %v", err)
		}
	}
	var calls []string
	var gotGroups []int
	e.p.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) {
		calls = append(calls, "marker")
		return []host.Leftover{{PID: 101, Command: "node", Found: "marker"}, {PID: 102, Command: "sleep", Found: "marker"}}, nil
	}
	e.p.reapGroups = func(pgids []int, _ time.Time, _ string, _ int, _, _ time.Duration) ([]host.Leftover, error) {
		calls = append(calls, "group")
		gotGroups = pgids
		return []host.Leftover{{PID: 102, Command: "sleep", Found: "group"}, {PID: 103, Command: "sleep", Found: "group"}},
			errors.New("kill 104 failed")
	}
	e.task(t, "lg-order")
	if out := e.run(t, "lg-order"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if want := []string{"marker", "group"}; !slices.Equal(calls[:2], want) {
		t.Fatalf("reap calls = %v, want the marker reap before the group reap for a1", calls)
	}
	if pid := loPid(t, dir); !slices.Contains(gotGroups, pid) {
		t.Fatalf("group reap got %v, want the sleeper's group %d", gotGroups, pid)
	}
	line := "lg-order a1: killed 3 leftover process(es) started by the attempt: node, sleep"
	if n := strings.Count(e.out.String(), line); n != 1 {
		t.Fatalf("log has %d lines %q, want 1:\n%s", n, line, e.out)
	}
	warn := "lg-order a1: warning: could not check the worker's process groups for leftover processes: kill 104 failed; stop them by hand"
	if !strings.Contains(e.out.String(), warn) {
		t.Fatalf("log lacks %q:\n%s", warn, e.out)
	}
	evs := e.events(t, "lg-order", "leftover_killed")
	var a1 []map[string]any
	for _, ev := range evs {
		if ev["n"] == float64(1) && ev["role"] == "implementer" {
			a1 = append(a1, ev)
		}
	}
	if len(a1) != 1 {
		t.Fatalf("leftover_killed events = %v, want 1 for a1 implementer", evs)
	}
	b, _ := json.Marshal(a1[0]["pids"])
	f, _ := json.Marshal(a1[0]["found"])
	if string(b) != "[101,102,103]" || string(f) != `["marker","marker","group"]` {
		t.Fatalf("event = %v, want pids [101,102,103] found [marker marker group]", a1[0])
	}
	if st := e.attemptStatuses(t, "lg-order"); len(st) == 0 || st[0] != "implementer:ok" {
		t.Fatalf("attempt statuses = %v, want the first ok", st)
	}
}
