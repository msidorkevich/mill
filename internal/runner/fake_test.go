package runner

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestFakePlaysStepsInOrderPerRole(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{
		RoleImplementer: {
			{Output: []byte(`{"summary":"first"}`)},
			{Output: []byte(`{"summary":"second"}`)},
		},
		RoleVerifier: {{Output: []byte(`{"verdict":"pass"}`)}},
	})
	ctx := context.Background()
	for _, want := range []string{`{"summary":"first"}`, `{"summary":"second"}`} {
		res, err := f.Run(ctx, Request{Role: RoleImplementer})
		if err != nil || res.Status != StatusOK || string(res.Output) != want {
			t.Fatalf("Run = %+v, %v; want output %s", res, err, want)
		}
	}
	res, err := f.Run(ctx, Request{Role: RoleVerifier, Prompt: "check it"})
	if err != nil || string(res.Output) != `{"verdict":"pass"}` {
		t.Fatalf("verifier = %+v, %v", res, err)
	}
	if _, err := f.Run(ctx, Request{Role: RoleImplementer}); !errors.Is(err, ErrScriptExhausted) {
		t.Fatalf("err = %v, want ErrScriptExhausted", err)
	}
	calls := f.Calls()
	if len(calls) != 4 || calls[2].Prompt != "check it" {
		t.Fatalf("calls recorded wrong: %+v", calls)
	}
}

func TestFakeReportsUsageIncrements(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{
		Usage: []budget.Usage{{InputTokens: 100, CostUSD: 0.1}, {OutputTokens: 50, CostUSD: 0.2}},
	}}})
	var seen []budget.Usage
	res, err := f.Run(context.Background(), Request{
		Role:    RoleImplementer,
		OnUsage: func(d budget.Usage) { seen = append(seen, d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0].InputTokens != 100 || seen[1].OutputTokens != 50 {
		t.Fatalf("increments = %+v", seen)
	}
	if res.Usage.InputTokens != 100 || res.Usage.OutputTokens != 50 {
		t.Fatalf("total usage = %+v", res.Usage)
	}
	if string(res.Output) != "{}" {
		t.Fatalf("default output = %s, want {}", res.Output)
	}
}

// A caller enforcing a budget cancels the context from OnUsage; the fake stops at once.
func TestFakeStopsWhenCancelledMidRun(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{
		Usage: []budget.Usage{{InputTokens: 300}, {InputTokens: 300}, {InputTokens: 300}},
	}}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	limit := budget.Limits{Tokens: 500}
	var spent budget.Usage
	res, err := f.Run(ctx, Request{
		Role: RoleImplementer,
		OnUsage: func(d budget.Usage) {
			spent = spent.Add(d)
			if over, _ := budget.Exceeded(spent, limit, budget.CountBillable); over {
				cancel()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusCancelled {
		t.Fatalf("status = %s, want cancelled", res.Status)
	}
	if res.Usage.InputTokens != 600 {
		t.Fatalf("usage = %d, want 600 (stopped after the second increment)", res.Usage.InputTokens)
	}
}

func TestFakeScriptedError(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{Error: "model refused"}}})
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusError || res.Error != "model refused" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
}

func TestFakeWritesFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	f := NewFake(Script{RoleImplementer: {{Files: map[string]string{"pkg/a.go": "package pkg\n"}}}})
	if _, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: dir}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "pkg", "a.go"))
	if err != nil || string(got) != "package pkg\n" {
		t.Fatalf("file = %q, %v", got, err)
	}
}

func TestFakeRefusesPathsOutsideDir(t *testing.T) {
	t.Parallel()
	for _, p := range []string{"../escape.txt", "/etc/passwd", "a/../../b"} {
		f := NewFake(Script{RoleImplementer: {{Files: map[string]string{p: "x"}}}})
		if _, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: t.TempDir()}); err == nil {
			t.Errorf("path %q accepted", p)
		}
	}
}

func TestLoadFakeScript(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "script.json")
	data := `{"implementer":[{"output":{"summary":"ok"},"usage":[{"input_tokens":5,"cost_usd":0.01}]}]}`
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadFakeScript(p)
	if err != nil {
		t.Fatal(err)
	}
	steps := s.Roles[RoleImplementer]
	if len(steps) != 1 || steps[0].Usage[0].InputTokens != 5 || string(steps[0].Output) != `{"summary":"ok"}` {
		t.Fatalf("script = %+v", s)
	}
	if err := os.WriteFile(p, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadFakeScript(p); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestLoadFakeScriptTasksKey(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "script.json")
	data := `{"implementer":[{"output":{"summary":"role"}}],"tasks":{"g/a":{"implementer":[{"output":{"summary":"a"}}]}}}`
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := LoadFakeScript(p)
	if err != nil {
		t.Fatal(err)
	}
	f := NewFake(s)
	ctx := context.Background()
	for _, c := range []struct{ task, want string }{{"g/a", `{"summary":"a"}`}, {"g/b", `{"summary":"role"}`}} {
		res, err := f.Run(ctx, Request{Role: RoleImplementer, TaskID: c.task})
		if err != nil || string(res.Output) != c.want {
			t.Fatalf("task %s: %s, %v; want %s", c.task, res.Output, err, c.want)
		}
	}
	// the task script is exhausted independently of the role script
	if _, err := f.Run(ctx, Request{Role: RoleImplementer, TaskID: "g/a"}); !errors.Is(err, ErrScriptExhausted) {
		t.Fatalf("err = %v, want ErrScriptExhausted", err)
	}
}

func TestFakeDelayHonoursCancellation(t *testing.T) {
	t.Parallel()
	// The first delay outlasts any test binary, so only the cancellation can end it.
	f := NewFake(Script{RoleImplementer: {{DelayMS: math.MaxInt32}, {DelayMS: 20}}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := f.Run(ctx, Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusCancelled {
		t.Fatalf("res = %+v err = %v, want StatusCancelled", res, err)
	}
	res, err = f.Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("delayed step: %+v %v", res, err)
	}
}

func TestFakeStepEndsTransient(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{Error: "Request timed out", Transient: true}, {Error: "boom"}}})
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusTransient || res.Error != "Request timed out" {
		t.Fatalf("Run = %+v, %v; want transient", res, err)
	}
	res, err = f.Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusError {
		t.Fatalf("Run = %+v, %v; want error", res, err)
	}
}

func TestFakeScriptFileTransientStep(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "script.json")
	if err := os.WriteFile(p, []byte(`{"implementer":[{"error":"overloaded","transient":true}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := LoadFakeScript(p)
	if err != nil {
		t.Fatal(err)
	}
	res, err := NewFake(fs).Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || res.Status != StatusTransient {
		t.Fatalf("Run = %+v, %v; want transient", res, err)
	}
}

func TestFakeShellRunsInDirWithExactEnv(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := `printf '%s' "$MILL_ATTEMPT" > attempt.txt && pwd > cwd.txt`
	f := NewFake(Script{RoleImplementer: {{Shell: script}}})
	env := []string{"PATH=" + os.Getenv("PATH"), "MILL_ATTEMPT=3"}
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: dir, Env: env})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "attempt.txt"))
	if err != nil || string(got) != "3" {
		t.Fatalf("MILL_ATTEMPT seen = %q, %v; want 3", got, err)
	}
	cwd, err := os.ReadFile(filepath.Join(dir, "cwd.txt"))
	if err != nil {
		t.Fatal(err)
	}
	// pwd may spell the temporary directory through a symlink (/var is /private/var on macOS).
	want, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(cwd)); got != want {
		t.Fatalf("shell ran in %q; want %q", got, want)
	}
}

func TestFakeShellNilEnvIsEmpty(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// Only the shell builtins are used: with an empty environment there is no PATH to search.
	script := `if [ -z "${HOME:-}" ]; then printf empty > env.txt; else printf inherited > env.txt; fi`
	f := NewFake(Script{RoleImplementer: {{Shell: script}}})
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: dir})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	got, err := os.ReadFile(filepath.Join(dir, "env.txt"))
	if err != nil || string(got) != "empty" {
		t.Fatalf("environment = %q, %v; want empty", got, err)
	}
}

func TestFakeShellReturnsWhenShellExitsDespiteBackgroundJob(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The background job never ends by itself, so Run returning while it is alive shows that
	// Run did not wait for it.
	script := "(" + untilTestEnds(t) + ") >/dev/null 2>&1 &\nprintf '%s' $! > bg.pid; printf done > done.txt"
	f := NewFake(Script{RoleImplementer: {{Shell: script}}})
	env := []string{"PATH=" + os.Getenv("PATH")}
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: dir, Env: env})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	bg := fsgReadInt(t, filepath.Join(dir, "bg.pid"))
	t.Cleanup(func() {
		if err := syscall.Kill(bg, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("stop the background job %d: %v", bg, err)
		}
	})
	if err := syscall.Kill(bg, 0); err != nil {
		t.Fatalf("background job %d is gone when Run returned (%v); want it still running", bg, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "done.txt")); err != nil {
		t.Fatalf("shell did not finish: %v", err)
	}
}

func TestFakeShellFailureEndsWithStatusError(t *testing.T) {
	t.Parallel()
	f := NewFake(Script{RoleImplementer: {{Shell: `echo broken; exit 3`}}})
	env := []string{"PATH=" + os.Getenv("PATH")}
	res, err := f.Run(context.Background(), Request{Role: RoleImplementer, Dir: t.TempDir(), Env: env})
	if err != nil || res.Status != StatusError || !strings.Contains(res.Error, "exit status 3") {
		t.Fatalf("Run = %+v, %v; want StatusError with exit status 3", res, err)
	}
}

func TestFakeShellRunsAfterUsageAndBeforeFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The shell fails if the scripted file already exists, so it must run before Files are written.
	script := `if [ -e made.txt ]; then exit 1; fi`
	f := NewFake(Script{RoleImplementer: {{
		Shell: script,
		Usage: []budget.Usage{{InputTokens: 9}},
		Files: map[string]string{"made.txt": "x"},
	}}})
	env := []string{"PATH=" + os.Getenv("PATH")}
	var seen budget.Usage
	res, err := f.Run(context.Background(), Request{
		Role:    RoleImplementer,
		Dir:     dir,
		Env:     env,
		OnUsage: func(d budget.Usage) { seen = seen.Add(d) },
	})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	if seen.InputTokens != 9 || res.Usage.InputTokens != 9 {
		t.Fatalf("usage reported %+v, result %+v; want 9 input tokens", seen, res.Usage)
	}
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err != nil {
		t.Fatalf("scripted file not written after shell: %v", err)
	}
}

func TestFakeShellCancelledWithContextEndsCancelled(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	script := "touch started.txt && " + untilTestEnds(t)
	f := NewFake(Script{RoleImplementer: {{Shell: script}}})
	env := []string{"PATH=" + os.Getenv("PATH")}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan Result, 1)
	go func() {
		res, _ := f.Run(ctx, Request{Role: RoleImplementer, Dir: dir, Env: env})
		done <- res
	}()
	started := filepath.Join(dir, "started.txt")
	testenv.Eventually(t, "the shell to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	})
	cancel()
	// The shell never ends by itself, so Run returns only through the cancellation.
	if res := testenv.Receive(t, "the result of the cancelled Run", done); res.Status != StatusCancelled {
		t.Fatalf("status = %s, want cancelled", res.Status)
	}
}

func TestFakeShellReportsItsPidToOnStartBeforeItExits(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The shell exits zero only once OnStart has made release.txt, so OnStart must run while it is
	// alive. The loop gives up only at the test binary's deadline (it counts completed 10ms
	// sleeps), so that a missing call fails the test instead of hanging it.
	rounds := testenv.HangLimit(t) / (10 * time.Millisecond)
	script := `printf '%s' $$ > pid.txt
n=0
while [ ! -e release.txt ]; do
	[ $n -le ` + strconv.FormatInt(int64(rounds), 10) + ` ] || exit 1
	if sleep 0.01; then n=$((n+1)); fi
done`
	f := NewFake(Script{RoleImplementer: {{Shell: script}}})
	var got []Started
	res, err := f.Run(context.Background(), Request{
		Role: RoleImplementer, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH")},
		OnStart: func(s Started) {
			got = append(got, s)
			if err := os.WriteFile(filepath.Join(dir, "release.txt"), nil, 0o644); err != nil {
				t.Error(err)
			}
		},
	})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	if len(got) != 1 {
		t.Fatalf("OnStart called %d times, want once", len(got))
	}
	want := Started{PID: fsgReadInt(t, filepath.Join(dir, "pid.txt")), Command: "sh"}
	if got[0] != want {
		t.Fatalf("Started = %+v, want %+v", got[0], want)
	}
}

func TestFakeShellLeadsItsOwnProcessGroup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("process groups are a unix feature")
	}
	dir := t.TempDir()
	f := NewFake(Script{RoleImplementer: {{Shell: `ps -o pgid= -p $$ > pgid.txt`}}})
	var pid int
	res, err := f.Run(context.Background(), Request{
		Role: RoleImplementer, Dir: dir, Env: []string{"PATH=" + os.Getenv("PATH")},
		OnStart: func(s Started) { pid = s.PID },
	})
	if err != nil || res.Status != StatusOK {
		t.Fatalf("Run = %+v, %v; want OK", res, err)
	}
	if pgid := fsgReadInt(t, filepath.Join(dir, "pgid.txt")); pid == 0 || pgid != pid {
		t.Fatalf("shell process group = %d, pid = %d; want the shell to lead its group", pgid, pid)
	}
}

// fsgReadInt returns the integer a shell step wrote to path.
func fsgReadInt(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return n
}

func TestFakeAuthErrorStepReportsUsageAndEndsWithStatusAuth(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "script.json")
	script := `{"implementer":[{"auth_error":"Failed to authenticate","usage":[{"input_tokens":7,"cost_usd":0.1}]}]}`
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	fs, err := LoadFakeScript(path)
	if err != nil {
		t.Fatal(err)
	}
	var seen budget.Usage
	res, err := NewFake(fs).Run(context.Background(), Request{
		Role:    RoleImplementer,
		OnUsage: func(d budget.Usage) { seen = seen.Add(d) },
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusAuth || res.Error != "Failed to authenticate" {
		t.Fatalf("result = %+v", res)
	}
	if res.Usage == (budget.Usage{}) || res.Usage != seen {
		t.Fatalf("usage = %+v, reported %+v", res.Usage, seen)
	}
}
