package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

type fixture struct {
	dir    string
	root   string
	st     *store.Store
	stderr *bytes.Buffer
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	dir := t.TempDir()
	root := filepath.Join(dir, "repo")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dir, "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &fixture{dir: dir, root: root, st: st, stderr: &bytes.Buffer{}}
}

// runner returns a Runner whose clock advances by step on every call.
func (f *fixture) runner(cfg config.Config, step time.Duration) Runner {
	at := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	return Runner{
		Store:  f.st,
		Cfg:    cfg,
		Root:   f.root,
		Stderr: f.stderr,
		Now: func() time.Time {
			t := at
			at = at.Add(step)
			return t
		},
	}
}

func (f *fixture) path(name string) string { return filepath.Join(f.dir, name) }

// hookConfig is the default config with a hook_timeout that only a hung hook reaches. Tests of
// the timeout set their own.
func hookConfig(t *testing.T) config.Config {
	t.Helper()
	cfg := config.Default()
	cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	return cfg
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func hookEvents(t *testing.T, st *store.Store) []store.Event {
	t.Helper()
	evs, err := st.Events(context.Background(), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for _, e := range evs {
		if e.Kind == RunEvent {
			out = append(out, e)
		}
	}
	return out
}

type runData struct {
	Event      string `json:"event"`
	Command    string `json:"command"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
	OutputTail string `json:"output_tail"`
	TimedOut   bool   `json:"timed_out"`
}

func onlyEvent(t *testing.T, st *store.Store) (store.Event, runData) {
	t.Helper()
	evs := hookEvents(t, st)
	if len(evs) != 1 {
		t.Fatalf("got %d %s events, want 1", len(evs), RunEvent)
	}
	var d runData
	if err := json.Unmarshal(evs[0].Data, &d); err != nil {
		t.Fatal(err)
	}
	return evs[0], d
}

func TestRunPassesDocumentOnStdinFromRepoRoot(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "cat > '" + f.path("stdin") + "'; pwd > '" + f.path("pwd") + "'; echo \"$MILL_HOOK_EVENT\" > '" + f.path("event") + "'"
	doc := map[string]string{"task": "g1/a", "branch": "mill/g1/a"}

	res, err := f.runner(cfg, 250*time.Millisecond).Run(context.Background(), "publish", "g1", "g1/a", doc)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped || res.ExitCode != 0 || res.TimedOut {
		t.Fatalf("result = %+v, want a successful run", res)
	}
	if res.Duration != 250*time.Millisecond {
		t.Errorf("duration = %s, want 250ms from the injected clock", res.Duration)
	}
	var got map[string]string
	if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &got); err != nil {
		t.Fatalf("stdin is not JSON: %v", err)
	}
	if got["task"] != "g1/a" || got["branch"] != "mill/g1/a" {
		t.Errorf("stdin document = %v", got)
	}
	wantRoot, _ := filepath.EvalSymlinks(f.root)
	gotRoot, _ := filepath.EvalSymlinks(strings.TrimSpace(read(t, f.path("pwd"))))
	if gotRoot != wantRoot {
		t.Errorf("hook ran in %q, want %q", gotRoot, wantRoot)
	}
	if ev := strings.TrimSpace(read(t, f.path("event"))); ev != "publish" {
		t.Errorf("MILL_HOOK_EVENT = %q, want publish", ev)
	}
	if f.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing for a successful hook", f.stderr.String())
	}
	ev, d := onlyEvent(t, f.st)
	if ev.GoalID != "g1" || ev.TaskID != "g1/a" {
		t.Errorf("event goal/task = %q/%q", ev.GoalID, ev.TaskID)
	}
	if d.Event != "publish" || d.Command != cfg.OnPublish || d.ExitCode != 0 || d.DurationMS != 250 || d.TimedOut {
		t.Errorf("event data = %+v", d)
	}
}

func TestRunUsesOnUpdateForUpdate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "touch '" + f.path("publish") + "'"
	cfg.OnUpdate = "touch '" + f.path("update") + "'"
	if _, err := f.runner(cfg, 0).Run(context.Background(), "update", "g1", "g1/a", struct{}{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.path("update")); err != nil {
		t.Errorf("on_update did not run: %v", err)
	}
	if _, err := os.Stat(f.path("publish")); err == nil {
		t.Error("on_publish ran for an update")
	}
}

func TestRunUnconfiguredHookIsSkippedWithoutEvent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnUpdate = "touch '" + f.path("update") + "'"

	res, err := f.runner(cfg, time.Second).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped {
		t.Errorf("result = %+v, want Skipped", res)
	}
	if evs := hookEvents(t, f.st); len(evs) != 0 {
		t.Errorf("got %d %s events for an unconfigured hook, want 0", len(evs), RunEvent)
	}
	if _, err := os.Stat(f.path("update")); err == nil {
		t.Error("on_update ran for a publish")
	}
	if f.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", f.stderr.String())
	}
}

func TestRunFailingHookIsReportedAndRecorded(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "echo first; echo boom >&2; exit 3"

	res, err := f.runner(cfg, 10*time.Millisecond).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatalf("Run returned %v for a failing hook, want nil", err)
	}
	if res.ExitCode != 3 || res.TimedOut || res.Tail != "first\nboom" {
		t.Errorf("result = %+v", res)
	}
	want := "hook on_publish for g1/a failed (exit 3): first\nboom; re-run it with `mill hook run g1/a`\n"
	if f.stderr.String() != want {
		t.Errorf("stderr = %q\nwant     %q", f.stderr.String(), want)
	}
	_, d := onlyEvent(t, f.st)
	if d.ExitCode != 3 || d.OutputTail != "first\nboom" || d.TimedOut || d.DurationMS != 10 {
		t.Errorf("event data = %+v", d)
	}
}

func TestRunKeepsOutputTail(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "i=1; while [ $i -le 30 ]; do echo line$i; i=$((i+1)); done; exit 1"

	res, err := f.runner(cfg, 0).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(res.Tail, "\n")
	if len(lines) != 20 || lines[0] != "line11" || lines[19] != "line30" {
		t.Errorf("tail = %q, want line11..line30", res.Tail)
	}

	cfg.OnPublish = "head -c 10000 /dev/zero | tr '\\0' x; exit 1"
	res, err = f.runner(cfg, 0).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tail) != 4096 {
		t.Errorf("tail is %d bytes, want 4096", len(res.Tail))
	}
}

func TestRunTimeoutKillsHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.HookTimeout = config.Duration{Duration: 300 * time.Millisecond}
	hang := newHangingCommand(t)
	cfg.OnPublish = hang.script

	res, err := f.runner(cfg, 5*time.Millisecond).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	hang.waitGone(t)
	if !res.TimedOut || res.ExitCode != -1 {
		t.Errorf("result = %+v, want timed out with exit -1", res)
	}
	if !strings.HasPrefix(f.stderr.String(), "hook on_publish for g1/a failed (timed out after 300ms): ") ||
		!strings.HasSuffix(f.stderr.String(), "; re-run it with `mill hook run g1/a`\n") {
		t.Errorf("stderr = %q", f.stderr.String())
	}
	_, d := onlyEvent(t, f.st)
	if !d.TimedOut || d.ExitCode != -1 {
		t.Errorf("event data = %+v", d)
	}
}

func TestRunTimeoutKillsHookChildren(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	// Only the hook's background child holds the FIFO open.
	hang := newHangingCommand(t)
	cfg.OnPublish = "{ " + hang.script + "; } & wait"

	// The test fires the timeout itself, once the child runs.
	expire := make(chan time.Time, 1)
	r := f.runner(cfg, 0)
	r.After = func(time.Duration) <-chan time.Time { return expire }
	type ran struct {
		res Result
		err error
	}
	done := make(chan ran, 1)
	ctx := testenv.HangContext(t)
	go func() {
		res, err := r.Run(ctx, "publish", "g1", "g1/a", struct{}{})
		done <- ran{res, err}
	}()

	testenv.Eventually(t, "the hook's child to run", func() bool {
		select {
		case got := <-done:
			t.Fatalf("hook ended before its timeout: result = %+v, err = %v", got.res, got.err)
		default:
		}
		return hang.running(t)
	})
	expire <- time.Time{}

	got := testenv.Receive(t, "the result of the timed-out hook", done)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if !got.res.TimedOut {
		t.Fatalf("result = %+v, want timed out", got.res)
	}
	hang.waitGone(t)
}

func TestRunPassesOnlyAllowedEnv(t *testing.T) {
	t.Setenv("MILL_TEST_HOOK_ALLOWED", "yes")
	t.Setenv("MILL_TEST_HOOK_SECRET", "leak")
	t.Setenv("JAVA_HOME", "/opt/test-jdk")
	t.Setenv("GRADLE_USER_HOME", "/opt/test-gradle-home")
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.HookEnv = []string{"MILL_TEST_HOOK_ALLOWED"}
	cfg.OnPublish = "env > '" + f.path("env") + "'"

	if _, err := f.runner(cfg, 0).Run(context.Background(), "publish", "g1", "g1/a", struct{}{}); err != nil {
		t.Fatal(err)
	}
	env := read(t, f.path("env"))
	if !strings.Contains(env, "MILL_TEST_HOOK_ALLOWED=yes\n") {
		t.Errorf("hook_env variable missing from hook env:\n%s", env)
	}
	if strings.Contains(env, "MILL_TEST_HOOK_SECRET") {
		t.Errorf("variable outside the allowlist reached the hook:\n%s", env)
	}
	if !strings.Contains(env, "MILL_HOOK_EVENT=publish\n") {
		t.Errorf("MILL_HOOK_EVENT missing:\n%s", env)
	}
	for _, k := range []string{"JAVA_HOME=", "GRADLE_USER_HOME="} {
		if strings.Contains(env, k) {
			t.Errorf("%s reached the hook without hook_env naming it:\n%s", strings.TrimSuffix(k, "="), env)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(env), "\n") {
		k, _, _ := strings.Cut(line, "=")
		switch k {
		case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "LANG", "LC_ALL", "LC_CTYPE",
			"MILL_TEST_HOOK_ALLOWED", "MILL_HOOK_EVENT",
			"PWD", "SHLVL", "_", "OLDPWD": // set by sh itself
		default:
			t.Errorf("unexpected variable %q in hook env", k)
		}
	}
}

func TestCheckSetsCheckEnvWithoutStdin(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cmd := "echo \"$MILL_HOOK_CHECK\" > '" + f.path("check") + "'; cat > '" + f.path("stdin") + "'; echo ok"

	tail, err := Check(context.Background(), cfg, f.root, cmd)
	if err != nil {
		t.Fatal(err)
	}
	if tail != "ok" {
		t.Errorf("tail = %q, want ok", tail)
	}
	if got := strings.TrimSpace(read(t, f.path("check"))); got != "1" {
		t.Errorf("MILL_HOOK_CHECK = %q, want 1", got)
	}
	if got := read(t, f.path("stdin")); got != "" {
		t.Errorf("stdin = %q, want empty", got)
	}
}

func TestCheckReportsFailureAndTimeout(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)

	tail, err := Check(context.Background(), cfg, f.root, "echo nope; exit 2")
	if err == nil || !strings.Contains(err.Error(), "exit 2") || tail != "nope" {
		t.Errorf("Check = %q, %v; want exit 2 error with tail nope", tail, err)
	}

	cfg.HookTimeout = config.Duration{Duration: 300 * time.Millisecond}
	hang := newHangingCommand(t)
	if _, err := Check(context.Background(), cfg, f.root, hang.script); err == nil || !strings.Contains(err.Error(), "timed out after 300ms") {
		t.Errorf("Check of a slow hook = %v, want timed out", err)
	}
	hang.waitGone(t)
}

func TestRunDeadlinePassedBeforeStartIsTimedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	// Only named in the messages: ctx has ended before the hook starts.
	cfg.HookTimeout = config.Duration{Duration: 10 * time.Second}
	cfg.OnPublish = "touch '" + f.path("ran") + "'"
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()

	res, err := f.runner(cfg, 0).Run(ctx, "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut || strings.Contains(res.Tail, "start sh -c") {
		t.Errorf("result = %+v, want timed out without a start failure", res)
	}
	if msg := f.stderr.String(); !strings.Contains(msg, "timed out after 10s") || strings.Contains(msg, "start sh -c") {
		t.Errorf("stderr = %q", msg)
	}
	_, d := onlyEvent(t, f.st)
	if !d.TimedOut || strings.Contains(d.OutputTail, "start sh -c") {
		t.Errorf("event data = %+v", d)
	}
	if _, err := os.Stat(f.path("ran")); err == nil {
		t.Error("the hook ran after its deadline")
	}

	tail, err := Check(ctx, cfg, f.root, "true")
	if err == nil || !strings.Contains(err.Error(), "timed out after 10s") || strings.Contains(tail, "start sh -c") {
		t.Errorf("Check = %q, %v; want timed out", tail, err)
	}
}

func TestStartFailureWithoutDeadlineIsNotTimedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "true"
	f.root = f.path("missing")

	res, err := f.runner(cfg, 0).Run(context.Background(), "publish", "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.TimedOut || res.ExitCode != -1 || !strings.Contains(res.Tail, "start sh -c") {
		t.Errorf("result = %+v, want a start failure", res)
	}
	_, d := onlyEvent(t, f.st)
	if d.TimedOut || d.ExitCode != -1 {
		t.Errorf("event data = %+v", d)
	}
}

func TestRunUpdateThatOpensNoPRForMergedOneSucceedsAndKeepsPRURL(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newFixture(t)
	if err := f.st.CreateTask(ctx, taskspec.Spec{ID: "x", Title: "x", Kind: "implement", Spec: "s", Acceptance: []string{"ok"}, Size: "S"}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SaveBranch(ctx, store.Branch{TaskID: "x", Name: "mill/x", Base: "main"}); err != nil {
		t.Fatal(err)
	}
	cfg := hookConfig(t)
	cfg.OnPublish = "echo https://github.example/o/r/pull/5"
	cfg.OnUpdate = "echo 'pull request #5 of review/x was already merged into main; no new pull request opened'"
	r := f.runner(cfg, time.Millisecond)
	for _, event := range []string{"publish", "update"} {
		res, err := r.Run(ctx, event, "", "x", struct{}{})
		if err != nil || res.Failed() {
			t.Fatalf("%s: result %+v, error %v, want success", event, res, err)
		}
	}
	if f.stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", f.stderr)
	}
	br, err := f.st.GetBranch(ctx, "x")
	if err != nil || br.PRURL != "https://github.example/o/r/pull/5" {
		t.Errorf("recorded PR URL = %q (%v), want it kept", br.PRURL, err)
	}
	evs, err := f.st.TaskEvents(ctx, "x")
	if err != nil {
		t.Fatal(err)
	}
	if reason, failed, err := PublishFailure(evs); failed || err != nil {
		t.Errorf("PublishFailure = %q, %v, %v, want no failure", reason, failed, err)
	}
}

func TestHookTimeoutKillsBackgroundChild(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	fifo := f.path("fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	pidfile := f.path("pid")
	// The shell blocks opening the FIFO (nobody writes it); the sleep child outlives it.
	cfg.OnPublish = "sleep 300 & echo $! > '" + pidfile + "'; echo started; read x < '" + fifo + "'"

	// The test fires the timeout itself, once the child has written its pid.
	expire := make(chan time.Time, 1)
	r := f.runner(cfg, 0)
	r.After = func(time.Duration) <-chan time.Time { return expire }
	type ran struct {
		res Result
		err error
	}
	done := make(chan ran, 1)
	ctx := testenv.HangContext(t)
	go func() {
		res, err := r.Run(ctx, "publish", "g1", "g1/a", struct{}{})
		done <- ran{res, err}
	}()

	var pid int
	testenv.Eventually(t, "the hook to write its child's pid", func() bool {
		select {
		case got := <-done:
			t.Fatalf("hook ended before its timeout: result = %+v, err = %v", got.res, got.err)
		default:
		}
		b, err := os.ReadFile(pidfile)
		if err != nil || !bytes.HasSuffix(b, []byte("\n")) {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil
	})
	// A failing test leaves no sleep behind.
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	expire <- time.Time{}

	got := testenv.Receive(t, "the result of the timed-out hook", done)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if !got.res.TimedOut || got.res.ExitCode != -1 {
		t.Fatalf("result = %+v, want timed out with exit -1", got.res)
	}
	testenv.Eventually(t, "the background child to be gone", func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

// Not parallel: it replaces the package's killGroup.
func TestHookReportsLeftoverKillFailure(t *testing.T) {
	saved := killGroup
	t.Cleanup(func() { killGroup = saved })
	killGroup = func(pgid int) error {
		// Still kill the group so nothing is left behind, but report a failure.
		if err := host.KillGroup(pgid); err != nil {
			t.Errorf("kill group %d: %v", pgid, err)
		}
		return errors.New("operation not permitted")
	}

	out := run(t.Context(), t.TempDir(), "echo done", nil, nil, time.Hour, nil, false)
	if out.exitCode != -1 || out.timedOut {
		t.Fatalf("outcome = %+v, want exit -1 for a hook whose leftovers could not be killed", out)
	}
	if want := "done\nkill leftover hook processes: operation not permitted"; out.tail != want {
		t.Fatalf("tail = %q, want %q", out.tail, want)
	}
}

func TestHookCancelledContextIsNamedInTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan outcome, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		done <- run(ctx, dir, "echo started; : > '"+started+"'; exec sleep 300", nil, nil, time.Hour, nil, false)
	}()
	testenv.EventuallyUntil(t, "the hook to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, testenv.End{What: "run returned", C: ended})
	cancel()

	out := testenv.Receive(t, "the outcome of the cancelled hook", done)
	if out.exitCode != -1 || out.timedOut {
		t.Fatalf("outcome = %+v, want exit -1 and not timed out", out)
	}
	if want := "started\ncontext canceled"; out.tail != want {
		t.Fatalf("tail = %q, want %q", out.tail, want)
	}
}
