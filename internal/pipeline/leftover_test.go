//go:build unix

package pipeline

import (
	"context"
	"encoding/json"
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

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// loSleepEnv turns the test binary into `sleep 300`. macOS hides the environment of Apple
// platform binaries such as /bin/sleep from ps, so the tests run a copy of the test binary
// named sleep instead (loSleepBin). Once running it creates the file named in loReadyEnv,
// when set.
const (
	loSleepEnv = "MILL_TEST_LO_SLEEP"
	loReadyEnv = "MILL_TEST_LO_READY"
)

func init() {
	if os.Getenv(loSleepEnv) != "1" {
		return
	}
	if ready := os.Getenv(loReadyEnv); ready != "" {
		if err := os.WriteFile(ready, nil, 0o644); err != nil {
			os.Stderr.WriteString("lo sleep helper: " + err.Error() + "\n")
			os.Exit(127)
		}
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// loSleepBin returns a copy of the test binary named sleep.
func loSleepBin(t *testing.T) string {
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

// loBackground returns a shell command that starts `sleep 300` in a new process group,
// output redirected, writes its pid to dir/pid and waits until it runs, so the process is
// the sleep itself (not a platform binary on the way to it) when the shell exits.
func loBackground(t *testing.T, dir string) string {
	t.Helper()
	return loSleepEnv + "=1 " + loReadyEnv + "=" + testenv.Quote(filepath.Join(dir, "ready")) + " " +
		testenv.PgrunPrefix() + " " + testenv.Quote(loSleepBin(t)) + " 300 >/dev/null 2>&1 & echo $! > " +
		testenv.Quote(filepath.Join(dir, "pid")) + "; " + testenv.WaitForFileScript(dir, "ready")
}

// loSetup is setup with millisecond reap timings.
func loSetup(t *testing.T, checkCmd string, script runner.Script, tweak func(*config.Config)) *env {
	t.Helper()
	e := setup(t, checkCmd, script, tweak)
	e.p.ReapGrace = 20 * time.Millisecond
	e.p.ReapPoll = time.Millisecond
	return e
}

// loUnrelated starts `sleep 300` in a new process group carrying a different attempt marker
// and returns a channel closed when it exits. Cleanup kills it.
func loUnrelated(t *testing.T) <-chan struct{} {
	t.Helper()
	argv := append(testenv.PgrunArgv(), loSleepBin(t), "300")
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = host.WithMarker(append(os.Environ(), loSleepEnv+"=1"), host.NewMarker("lo-unrelated", "a1", "implementer"))
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // its exit status is irrelevant; done reports that it exited
		close(done)
	}()
	t.Cleanup(func() {
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Errorf("kill the unrelated sleep: %v", err)
		}
		<-done
	})
	return done
}

// loPid reads the pid the background command wrote to dir/pid.
func loPid(t *testing.T, dir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		t.Fatalf("the shell step did not record the background pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

// loAssertGone polls until pid no longer exists; a killed orphan may take a moment to be
// reaped by init. If it is still there at the deadline the test kills it and fails.
func loAssertGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if time.Now().After(deadline) {
			if kerr := syscall.Kill(pid, syscall.SIGKILL); kerr != nil {
				t.Errorf("kill leftover %d: %v", pid, kerr)
			}
			t.Fatalf("leftover process %d still exists after the attempt (kill(0): %v)", pid, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func loAssertAlive(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
		t.Fatal("the unrelated process with a different marker was killed")
	default:
	}
}

// loAssertKilled checks the run log line and the leftover_killed event of attempt 1.
func loAssertKilled(t *testing.T, e *env, id string, pid int) {
	t.Helper()
	line := id + " a1: killed 1 leftover process(es) started by the attempt: sleep"
	if !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
	evs := e.events(t, id, "leftover_killed")
	if len(evs) != 1 {
		t.Fatalf("leftover_killed events = %v, want 1", evs)
	}
	ev := evs[0]
	b, _ := json.Marshal(ev)
	if ev["n"] != float64(1) || ev["role"] != "implementer" {
		t.Fatalf("event = %s", b)
	}
	pids, _ := ev["pids"].([]any)
	cmds, _ := ev["commands"].([]any)
	if len(pids) != 1 || pids[0] != float64(pid) || len(cmds) != 1 || cmds[0] != "sleep" {
		t.Fatalf("event = %s, want pid %d running sleep", b, pid)
	}
	// The marker reap runs first, so a process the group sampling also saw counts as found
	// by the marker.
	if found, _ := ev["found"].([]any); len(found) != 1 || found[0] != "marker" {
		t.Fatalf("event = %s, want found [marker]", b)
	}
}

func loImpl(shell string) runner.Step {
	s := impl(map[string]string{"hello.txt": "hello\n"})
	s.Shell = shell
	return s
}

func TestAttemptLeftoverIsKilledAfterAnOkAttempt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {loImpl(loBackground(t, dir))},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	unrelated := loUnrelated(t)
	e.task(t, "lo-ok")
	if out := e.run(t, "lo-ok"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	pid := loPid(t, dir)
	loAssertGone(t, pid)
	loAssertAlive(t, unrelated)
	loAssertKilled(t, e, "lo-ok", pid)
}

func TestAttemptLeftoverMarkerIsInTheRequestEnvAndTheAttemptRow(t *testing.T) {
	t.Parallel()
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "lo-env")
	e.run(t, "lo-env")
	var marker string
	for _, c := range e.fake.Calls() {
		if c.Role != runner.RoleImplementer {
			continue
		}
		for _, kv := range c.Env {
			if v, ok := strings.CutPrefix(kv, host.AttemptEnv+"="); ok {
				marker = v
			}
		}
	}
	prefix := "lo-env/a1/implementer/"
	if !strings.HasPrefix(marker, prefix) || len(marker) == len(prefix) {
		t.Fatalf("request %s = %q, want %s<random>", host.AttemptEnv, marker, prefix)
	}
	as, err := e.p.Store.Attempts(context.Background(), "lo-env")
	if err != nil {
		t.Fatal(err)
	}
	if len(as) == 0 || as[0].Marker != marker {
		t.Fatalf("attempts = %+v, want the first to store marker %q", as, marker)
	}
}

func TestAttemptLeftoverIsKilledAfterAnErrorAttempt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	failing := loImpl(loBackground(t, dir) + "; exit 1")
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {failing, impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	unrelated := loUnrelated(t)
	e.task(t, "lo-err")
	if _, err := e.p.Run(context.Background(), "lo-err"); err != nil {
		t.Logf("Run: %v", err) // the outcome after the failed attempt does not matter here
	}
	if st := e.attemptStatuses(t, "lo-err"); len(st) == 0 || st[0] != "implementer:error" {
		t.Fatalf("attempt statuses = %v, want the first to be error\n%s", st, e.out)
	}
	pid := loPid(t, dir)
	loAssertGone(t, pid)
	loAssertAlive(t, unrelated)
	loAssertKilled(t, e, "lo-err", pid)
}

// loShellFirst starts a shell command with the request's environment, then hands the request
// to the fake runner: a budget kill cancels the fake before its own Shell step would run.
type loShellFirst struct {
	*runner.Fake
	shell string
}

func (r loShellFirst) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer && r.shell != "" {
		cmd := exec.Command("/bin/sh", "-c", r.shell)
		cmd.Dir = req.Dir
		cmd.Env = append([]string{}, req.Env...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return runner.Result{}, errors.New("start the background process: " + err.Error() + ": " + string(out))
		}
	}
	return r.Fake.Run(ctx, req)
}

func TestAttemptLeftoverIsKilledAfterABudgetKill(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(nil, budget.Usage{CostUSD: 0.3}, budget.Usage{CostUSD: 0.3}, budget.Usage{CostUSD: 0.3})},
	}, func(c *config.Config) {
		c.Budget.Attempt = budget.Limits{USD: 0.5}
		c.Budget.Size = nil
	})
	e.p.Runner = loShellFirst{Fake: e.fake, shell: loBackground(t, dir)}
	unrelated := loUnrelated(t)
	e.task(t, "lo-budget")
	out := e.run(t, "lo-budget")
	if out.Status != store.TaskBlocked || !strings.Contains(out.Reason, "budget exceeded") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if st := e.attemptStatuses(t, "lo-budget"); len(st) != 1 || st[0] != "implementer:"+string(runner.StatusBudgetExceeded) {
		t.Fatalf("attempt statuses = %v\n%s", st, e.out)
	}
	pid := loPid(t, dir)
	loAssertGone(t, pid)
	loAssertAlive(t, unrelated)
	loAssertKilled(t, e, "lo-budget", pid)
}

func TestAttemptLeftoverReapFailureIsLoggedAsAWarning(t *testing.T) {
	t.Parallel()
	e := loSetup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.p.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) {
		return nil, errors.New("ps failed")
	}
	e.task(t, "lo-warn")
	if out := e.run(t, "lo-warn"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	line := "lo-warn a1: warning: could not check for leftover processes: ps failed; stop them by hand"
	if !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
	if st := e.attemptStatuses(t, "lo-warn"); len(st) == 0 || st[0] != "implementer:ok" {
		t.Fatalf("attempt statuses = %v, want the first ok", st)
	}
}

func TestGateLeftoverIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	check := loBackground(t, dir)
	e := loSetup(t, check, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	unrelated := loUnrelated(t)
	e.task(t, "lo-gate")
	if out := e.run(t, "lo-gate"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	loAssertGone(t, loPid(t, dir))
	loAssertAlive(t, unrelated)
	line := "lo-gate a1: killed 1 leftover process(es) started by the gate: sleep"
	if !strings.Contains(e.out.String(), line) {
		t.Fatalf("log lacks %q:\n%s", line, e.out)
	}
	evs := e.events(t, "lo-gate", "leftover_killed")
	if len(evs) != 1 || evs[0]["role"] != "gate" || evs[0]["cmd"] != check || evs[0]["n"] != float64(1) {
		t.Fatalf("leftover_killed events = %v, want one for the gate command", evs)
	}
}
