package gatecmd

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

const taskID = "g1/a"

// commandTimeout bounds each gate command; they are expected to finish, so it is one no
// loaded machine reaches.
const commandTimeout = 24 * time.Hour

// env is a temporary repository with a store holding task g1/a, whose branch has a worktree.
type env struct {
	root    string
	wt      string // the task's worktree
	head    string // the task branch's head
	s       *store.Store
	d       Deps
	cfg     config.Config
	counter string // every gate command appends a line here
	clock   time.Time
	home    string
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeCommit(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

// gatecmdTmpl is the repository setup starts from: main with a.txt committed.
var gatecmdTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root := dir
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", ".gitignore"},
		{"add", "a.txt"},
		{"commit", "-q", "-m", "init"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	root := gatecmdTmpl.Copy(t)
	base := git(t, root, "rev-parse", "HEAD")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &env{root: root, clock: time.Unix(1_000_000, 0).UTC(), counter: filepath.Join(t.TempDir(), "counter"), home: t.TempDir()}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return e.clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e.s = s
	pl := plan.Plan{Goal: "gate", Tasks: []taskspec.Spec{{ID: "a", Title: "Task a", Kind: "implement", Spec: "change a",
		Acceptance: []string{"a changes"}, Owns: []string{}, Size: "S"}}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "gate", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e.wt = filepath.Join(t.TempDir(), "a")
	name := "mill/" + taskID
	git(t, root, "worktree", "add", "-q", "-b", name, e.wt, base)
	e.head = writeCommit(t, e.wt, "a.txt", "two\n", "work on a")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: taskID, Name: name, Base: "main", BaseSHA: base, StartSHA: base,
		HeadSHA: e.head, GateSHA: e.head, Worktree: e.wt}); err != nil {
		t.Fatal(err)
	}

	e.cfg = config.Default()
	e.cfg.WorktreeRoot = t.TempDir()
	e.cfg.GateTimeout = config.Duration{Duration: commandTimeout}
	e.d = Deps{
		Store: s, Config: func() config.Config { return e.cfg }, Paths: paths, Host: host.NewExec(),
		Now: func() time.Time { return e.clock }, Home: e.home,
		Env:       []string{"PATH=" + os.Getenv("PATH"), "HOME=" + e.home},
		ReapGrace: time.Millisecond, ReapPoll: time.Millisecond,
	}
	return e
}

// gateCmd is a command that records a line in the counter file and the directory it ran in
// in dirFile, then exits with code.
func (e *env) gateCmd(t *testing.T, code int) (cmd, dirFile string) {
	dirFile = filepath.Join(t.TempDir(), "dir")
	return "echo ran >> " + testenv.Quote(e.counter) + "; pwd > " + testenv.Quote(dirFile) + "; exit " + strconv.Itoa(code), dirFile
}

// input is a gate input of the task's head running cmds.
func (e *env) input(t *testing.T, cmds ...string) Input {
	return Input{Commit: e.head, TaskID: taskID, Cmds: cmds, Fingerprint: store.GateFingerprint(strings.Join(cmds, "\n"), nil, nil, nil),
		Label: "test gate", LogDir: t.TempDir(), Root: e.root}
}

// queueAndClaim queues in and claims it as a worker would.
func (e *env) queueAndClaim(t *testing.T, in Input) store.Command {
	t.Helper()
	ctx := context.Background()
	id, err := Queue(ctx, e.s, in, 0, "test", e.clock)
	if err != nil {
		t.Fatal(err)
	}
	c, ok, err := e.s.ClaimCommand(ctx, store.NewClaimer("test"), e.clock)
	if err != nil || !ok || c.ID != id {
		t.Fatalf("claim = %+v, %v, %v; want command %d", c, ok, err, id)
	}
	return c
}

// runs is how many gate commands ran.
func (e *env) runs(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(e.counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "ran\n")
}

func (e *env) tree(t *testing.T, rev string) string {
	t.Helper()
	return git(t, e.root, "rev-parse", rev+"^{tree}")
}

// assertGone checks that dir does not exist and git records no worktree there.
func (e *env) assertGone(t *testing.T, dirFile string) {
	t.Helper()
	b, err := os.ReadFile(dirFile)
	if err != nil {
		t.Fatalf("the gate command did not record its directory: %v", err)
	}
	dir := strings.TrimSpace(string(b))
	if dir == e.wt || dir == e.root {
		t.Fatalf("the gate ran in %s; want a throwaway worktree", dir)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("throwaway worktree %s still exists (stat: %v)", dir, err)
	}
	if list := git(t, e.root, "worktree", "list", "--porcelain"); strings.Contains(list, dir) {
		t.Fatalf("git still records the throwaway worktree %s:\n%s", dir, list)
	}
}

func TestGateWhoseCommitMovedIsSkippedAndChangesNothing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	c := e.queueAndClaim(t, in)
	moved := writeCommit(t, e.wt, "a.txt", "three\n", "more work on a")

	taskBefore, err := e.s.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	brBefore, err := e.s.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	evBefore, err := e.s.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	want := "commit " + strx.Short(e.head) + " is no longer the head of " + taskID + " (" + strx.Short(moved) + ")"
	if out.Status != store.CommandSkipped || out.Reason != want {
		t.Fatalf("outcome = %+v; want skipped with %q", out, want)
	}
	got, err := e.s.CommandByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.CommandSkipped || got.Outcome != want || got.ResultRef != "" {
		t.Fatalf("command = %+v; want skipped with %q and no result_ref", got, want)
	}
	if _, err := os.Stat(e.counter); !os.IsNotExist(err) {
		t.Fatalf("check_cmd ran: counter file exists (stat: %v)", err)
	}
	for _, tree := range []string{e.tree(t, e.head), e.tree(t, moved)} {
		if _, ok, err := e.s.PassedGate(ctx, tree, in.Fingerprint); err != nil || ok {
			t.Fatalf("gate_results for tree %s: ok=%v err=%v; want none", tree, ok, err)
		}
	}
	evAfter, err := e.s.Events(ctx, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evAfter) != len(evBefore) {
		t.Fatalf("events = %d after the skip, %d before; want none added: %+v", len(evAfter), len(evBefore), evAfter[len(evBefore):])
	}
	taskAfter, err := e.s.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if taskAfter.Status != taskBefore.Status || taskAfter.Phase != taskBefore.Phase || taskAfter.Reason != taskBefore.Reason {
		t.Fatalf("task = %s/%s/%q after the skip, %s/%s/%q before; want unchanged",
			taskAfter.Status, taskAfter.Phase, taskAfter.Reason, taskBefore.Status, taskBefore.Phase, taskBefore.Reason)
	}
	brAfter, err := e.s.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if brAfter != brBefore {
		t.Fatalf("branch row = %+v after the skip, %+v before; want unchanged", brAfter, brBefore)
	}
	if tip := git(t, e.root, "rev-parse", "mill/"+taskID); tip != moved {
		t.Fatalf("branch tip = %s; want %s unchanged", tip, moved)
	}
}

func TestGateReusesRecordedPassOfSameTreeWithoutRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	tree := e.tree(t, e.head)
	if err := e.s.RecordGatePass(ctx, tree, in.Fingerprint, "g1/other", json.RawMessage(`{"passed":true,"commands":[{"cmd":"earlier","exit":0,"log_path":"","tail":""}]}`)); err != nil {
		t.Fatal(err)
	}
	c := e.queueAndClaim(t, in)
	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.CommandDone || !out.Reused {
		t.Fatalf("outcome = %+v; want done, reused", out)
	}
	if n := e.runs(t); n != 0 {
		t.Fatalf("check_cmd ran %d times; want none", n)
	}
	g, status, _, err := Result(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status != store.CommandDone || !g.Passed || len(g.Commands) != 1 || g.Commands[0].Cmd != "earlier" {
		t.Fatalf("result = %+v, %s; want the reused pass, done", g, status)
	}
}

func TestGatePassRecordsTreeAndWritesResultFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, dirFile := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	c := e.queueAndClaim(t, in)
	if want := Key(e.tree(t, e.head), in.Fingerprint); c.Key != want {
		t.Fatalf("command key = %q; want %q", c.Key, want)
	}
	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.CommandDone || out.Reused {
		t.Fatalf("outcome = %+v; want done after running", out)
	}
	if n := e.runs(t); n != 1 {
		t.Fatalf("check_cmd ran %d times; want once", n)
	}
	got, err := e.s.CommandByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(e.d.Paths.Runs, "gates", strconv.FormatInt(c.ID, 10)+".json"); got.State != store.CommandDone || got.ResultRef != want {
		t.Fatalf("command = %+v; want done with result_ref %s", got, want)
	}
	b, err := os.ReadFile(got.ResultRef)
	if err != nil {
		t.Fatalf("result file: %v", err)
	}
	if !strings.Contains(string(b), `"passed": true`) || !strings.Contains(string(b), "echo ran") {
		t.Fatalf("result file does not hold the passing gate result:\n%s", b)
	}
	r, ok, err := e.s.PassedGate(ctx, e.tree(t, e.head), in.Fingerprint)
	if err != nil || !ok || r.TaskID != taskID {
		t.Fatalf("gate_results = %+v, %v, %v; want the pass of %s recorded", r, ok, err, taskID)
	}
	g, status, _, err := Result(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status != store.CommandDone || !g.Passed {
		t.Fatalf("result = %+v, %s; want passed, done", g, status)
	}
	e.assertGone(t, dirFile)
}

func TestGateRedFinishesFailedWithFailingCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, dirFile := e.gateCmd(t, 1)
	in := e.input(t, cmd)
	c := e.queueAndClaim(t, in)
	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.CommandFailed {
		t.Fatalf("outcome = %+v; want failed", out)
	}
	if n := e.runs(t); n != 2 {
		t.Fatalf("check_cmd ran %d times; want twice (the run and its re-run)", n)
	}
	got, err := e.s.CommandByID(ctx, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.CommandFailed || got.ResultRef == "" {
		t.Fatalf("command = %+v; want failed with result_ref set", got)
	}
	if _, err := os.Stat(got.ResultRef); err != nil {
		t.Fatalf("result file: %v", err)
	}
	g, status, reason, err := Result(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status != store.CommandFailed || g.Passed || len(g.Commands) != 1 || g.Commands[0].Cmd != cmd || g.Commands[0].Passed() {
		t.Fatalf("result = %+v, %s; want the failing command, failed", g, status)
	}
	if !strings.Contains(reason, cmd) {
		t.Fatalf("reason = %q; want it to name the failing command", reason)
	}
	if _, ok, err := e.s.PassedGate(ctx, e.tree(t, e.head), in.Fingerprint); err != nil || ok {
		t.Fatalf("gate_results: ok=%v err=%v; want no pass recorded", ok, err)
	}
	e.assertGone(t, dirFile)
}

func TestGateRunsInGivenDirAndLeavesIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, dirFile := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	in.Dir = e.wt
	c := e.queueAndClaim(t, in)
	if _, err := RunQueued(ctx, e.d, c); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(dirFile)
	if err != nil {
		t.Fatal(err)
	}
	// The shell reports the physical path, which differs from the given one when the temp
	// directory is reached through a symlink (/var is /private/var on macOS), so the two are
	// compared as files.
	dir := strings.TrimSpace(string(b))
	ran, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("the gate ran in %s: %v", dir, err)
	}
	given, err := os.Stat(e.wt)
	if err != nil {
		t.Fatalf("the given worktree is gone: %v", err)
	}
	if !os.SameFile(ran, given) {
		t.Fatalf("the gate ran in %s; want the given %s", dir, e.wt)
	}
	if _, err := os.Stat(e.wt); err != nil {
		t.Fatalf("the given worktree is gone: %v", err)
	}
}

func TestResultOfCommandNotEndedIsError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	id, err := Queue(ctx, e.s, e.input(t, cmd), 0, "test", e.clock)
	if err != nil {
		t.Fatal(err)
	}
	if _, status, _, err := Result(ctx, e.s, id); err == nil || status != store.CommandQueued {
		t.Fatalf("Result of a queued command = %s, %v; want an error", status, err)
	}
}

func TestAwaitReturnsOnceCommandEnds(t *testing.T) {
	t.Parallel()
	ctx := testenv.HangContext(t)
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	c := e.queueAndClaim(t, e.input(t, cmd))
	type res struct {
		c   store.Command
		err error
	}
	got := make(chan res, 1)
	runEnd := make(chan struct{})
	go func() {
		c, err := Await(ctx, e.s, c.ID, time.Millisecond, runEnd)
		got <- res{c, err}
	}()
	go func() {
		defer close(runEnd)
		if _, err := RunQueued(context.Background(), e.d, c); err != nil {
			t.Error(err)
		}
	}()
	r := testenv.Receive(t, "Await to return", got)
	if r.err != nil || r.c.State != store.CommandDone {
		t.Fatalf("Await = %+v, %v; want the done command", r.c, r.err)
	}
}

func TestAwaitFailsAtOnceWhenEndClosesFirst(t *testing.T) {
	t.Parallel()
	ctx := testenv.HangContext(t)
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	c := e.queueAndClaim(t, e.input(t, cmd))
	end := make(chan struct{})
	close(end)
	// A poll no test reaches: only the closed end can make Await return.
	_, err := Await(ctx, e.s, c.ID, 24*time.Hour, end)
	if err == nil || !strings.Contains(err.Error(), "ended while it is running") {
		t.Fatalf("Await = %v; want an error saying what runs it ended", err)
	}
}

// base is the task's starting point: the commit its branch was created at.
func (e *env) base(t *testing.T) string {
	t.Helper()
	return git(t, e.root, "rev-parse", "main")
}

// triagedInput is a task gate input of cmds whose failure is triaged against the task's
// starting point.
func (e *env) triagedInput(t *testing.T, cmds ...string) Input {
	in := e.input(t, cmds...)
	in.Triage = &TriageInput{Base: e.base(t)}
	return in
}

func TestTriagedGateRerunsAndRunsOnTheStartingPointInsideTheCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	// The command records the content of a.txt: "two" at the head, "one" at the start.
	cmd := "echo ran-$(cat a.txt) >> " + testenv.Quote(e.counter) + "; exit 1"
	c := e.queueAndClaim(t, e.triagedInput(t, cmd))
	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	if out.Status != store.CommandFailed {
		t.Fatalf("outcome = %+v; want failed", out)
	}
	lines := readLines(t, e.counter)
	heads := strings.Count(strings.Join(lines, " "), "ran-two")
	if heads < 2 || len(lines) != heads+1 || lines[len(lines)-1] != "ran-one" {
		t.Fatalf("runs = %v; want the head run, its re-run(s), then one run on the starting point", lines)
	}
	g, tg, state, _, err := ResultTriaged(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state != store.CommandFailed || g.Passed {
		t.Fatalf("result = %+v, %s; want a failed gate", g, state)
	}
	if tg == nil {
		t.Fatal("the result file holds no triage; want what the triage found")
	}
	if tg.Ran.Passed || len(tg.Ran.Commands) != 1 || tg.Ran.Commands[0].Cmd != cmd {
		t.Fatalf("first run = %+v; want the failing command", tg.Ran)
	}
	if tg.Outcome.BaseErr != nil || len(tg.Outcome.Base.Commands) != 1 || tg.Outcome.Base.Commands[0].Passed() {
		t.Fatalf("run on the starting point = %+v (err %v); want the command failing there too", tg.Outcome.Base, tg.Outcome.BaseErr)
	}
	if len(tg.Outcome.Flaky) != 0 {
		t.Fatalf("flaky = %v; want none", tg.Outcome.Flaky)
	}
}

func TestGateFailingOnDifferentTestsFailsAndItsResultNamesThemFlaky(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	counter := testenv.Quote(e.counter)
	cmd := "echo ran >> " + counter + "; n=$(wc -l < " + counter + "); [ $n -gt 2 ] || " +
		`{ printf -- '--- FAIL: Test%s (0.00s)\nFAIL\texample.com/a\t0.01s\n' $n; exit 1; }`
	c := e.queueAndClaim(t, e.input(t, cmd))
	out, err := RunQueued(ctx, e.d, c)
	if err != nil {
		t.Fatal(err)
	}
	if n := e.runs(t); out.Status != store.CommandFailed || n != 3 {
		t.Fatalf("outcome = %+v after %d runs; want failed after three", out, n)
	}
	g, tg, _, _, err := ResultTriaged(ctx, e.s, c.ID)
	if err != nil || g.Passed || tg == nil {
		t.Fatalf("result = %+v, triage %+v, %v; want a failed gate with its triage", g, tg, err)
	}
	if got := strings.Join(tg.Outcome.FlakyTests[cmd], ","); !tg.Outcome.Gate.Passed || got != "Test1,Test2" {
		t.Errorf("triage = %+v; want a pass with Test1 and Test2 flaky", tg.Outcome)
	}
}

func TestTriagedGateRecordsAFlakyCommandWithoutRunningTheStartingPoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	marker := filepath.Join(t.TempDir(), "failed-once")
	cmd := "echo ran-$(cat a.txt) >> " + testenv.Quote(e.counter) + "; if [ -f " + testenv.Quote(marker) + " ]; then exit 0; fi; touch " + testenv.Quote(marker) + "; exit 1"
	c := e.queueAndClaim(t, e.triagedInput(t, cmd))
	if _, err := RunQueued(ctx, e.d, c); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(readLines(t, e.counter), " "); got != "ran-two ran-two" {
		t.Fatalf("runs = %q; want the head run and its passing re-run, none on the starting point", got)
	}
	g, tg, _, _, err := ResultTriaged(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Passed || tg == nil || tg.Ran.Passed {
		t.Fatalf("result = %+v, triage %+v; want a pass after a failed first run", g, tg)
	}
	if len(tg.Outcome.Flaky) != 1 || tg.Outcome.Flaky[0] != cmd {
		t.Fatalf("flaky = %v; want [%s]", tg.Outcome.Flaky, cmd)
	}
	if len(tg.Outcome.Base.Commands) != 0 {
		t.Fatalf("run on the starting point = %+v; want none", tg.Outcome.Base)
	}
	// A pass found by triage is never recorded for reuse.
	if _, ok, err := e.s.PassedGate(ctx, e.tree(t, e.head), c.Key[strings.LastIndex(c.Key, " ")+1:]); err != nil || ok {
		t.Fatalf("gate_results: ok=%v err=%v; want no pass recorded", ok, err)
	}
}

func TestTriagedGateWithNoStartingPointRecordsWhyTheBaseDidNotRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 1)
	in := e.input(t, cmd)
	in.Triage = &TriageInput{}
	c := e.queueAndClaim(t, in)
	if _, err := RunQueued(ctx, e.d, c); err != nil {
		t.Fatal(err)
	}
	_, tg, state, _, err := ResultTriaged(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state != store.CommandFailed || tg == nil || tg.Outcome.BaseErr == nil || !strings.Contains(tg.Outcome.BaseErr.Error(), "no recorded starting point") {
		t.Fatalf("state %s, triage %+v; want a failure whose base error says there is no starting point", state, tg)
	}
}

func TestResultFileRoundTripsWhatTheTriageFound(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 1)
	c := e.queueAndClaim(t, e.triagedInput(t, cmd))
	failed := gate.Result{Reason: "failed", Commands: []gate.CmdResult{{Cmd: cmd, Exit: 1, Leftover: []string{"sleep"}}}, CPU: time.Second, CPUKnown: true}
	passed := gate.Result{Passed: true, Reason: "passed on its re-run", Commands: []gate.CmdResult{{Cmd: cmd}}, CPU: 2 * time.Second, CPUKnown: true}
	base := gate.Result{Commands: []gate.CmdResult{{Cmd: cmd, Exit: 2}}, CPU: 3 * time.Second, CPUKnown: true}
	to := gate.TriageOutcome{Gate: passed, Flaky: []string{cmd}, Failed: []int{0}, Base: base, BaseErr: errors.New("create base worktree: boom")}
	left := []TriageRun{{Step: "triage rerun", Result: failed}}
	ref := filepath.Join(t.TempDir(), "result.json")
	if err := writeResult(ref, passed, failed, &to, left); err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinishCommand(ctx, c.ID, store.CommandDone, "passed", ref, e.clock); err != nil {
		t.Fatal(err)
	}
	g, tg, _, _, err := ResultTriaged(ctx, e.s, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Passed || g.CPU != 2*time.Second || tg == nil {
		t.Fatalf("result = %+v, triage %+v; want the passing gate with its CPU time and the triage", g, tg)
	}
	if tg.Ran.Passed || tg.Ran.CPU != time.Second || !slices.Equal(tg.Ran.Commands[0].Leftover, []string{"sleep"}) {
		t.Fatalf("first run = %+v; want the failed run with its CPU time and leftovers", tg.Ran)
	}
	if !slices.Equal(tg.Outcome.Flaky, []string{cmd}) || !slices.Equal(tg.Outcome.Failed, []int{0}) || !tg.Outcome.Gate.Passed {
		t.Fatalf("outcome = %+v; want the flaky command and the passing gate", tg.Outcome)
	}
	if tg.Outcome.Base.CPU != 3*time.Second || tg.Outcome.Base.Commands[0].Exit != 2 || tg.Outcome.BaseErr == nil || tg.Outcome.BaseErr.Error() != "create base worktree: boom" {
		t.Fatalf("base = %+v, err %v; want the run on the starting point and its error", tg.Outcome.Base, tg.Outcome.BaseErr)
	}
	if len(tg.Leftovers) != 1 || tg.Leftovers[0].Step != "triage rerun" || !slices.Equal(tg.Leftovers[0].Result.Commands[0].Leftover, []string{"sleep"}) {
		t.Fatalf("leftovers = %+v; want the re-run's", tg.Leftovers)
	}
}

func TestTriageOfAGateCommandHoldsItsGateSlot(t *testing.T) {
	t.Parallel()
	e := setup(t)
	dir := t.TempDir()
	logFile := filepath.Join(t.TempDir(), "log")
	// At the head the command fails at once; on the starting point it waits for go-base.
	triaged := "if grep -q one a.txt; then echo start-base >> " + testenv.Quote(logFile) + "; " +
		testenv.WaitForFileUntilGoneScript(dir, "go-base") + "; echo end-base >> " + testenv.Quote(logFile) + "; fi; exit 1"
	first := e.queue(t, e.triagedInput(t, triaged), 0, 0)

	_, _, end := e.startExecutor(t, store.NewClaimer("test"), 1)
	testenv.EventuallyUntil(t, "the triage to run on the starting point", func() bool {
		return slices.Contains(readLines(t, logFile), "start-base")
	}, end)

	other := e.input(t, "echo other >> "+testenv.Quote(logFile))
	other.TaskID = ""
	second := e.queue(t, other, 1, 0)
	if s := e.state(t, second); s != store.CommandQueued {
		t.Fatalf("second gate command is %s while the triage holds the only slot; want queued", s)
	}
	release(t, dir, "go-base")
	e.waitState(t, first, store.CommandFailed, end)
	e.waitState(t, second, store.CommandDone, end)
	if got, want := strings.Join(readLines(t, logFile), " "), "start-base end-base other"; got != want {
		t.Fatalf("gate log = %q; want %q (the other gate only after the triage ended)", got, want)
	}
}

func TestQueueKeysATriagedGateByItsTaskAndStartingPoint(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 1)
	plain := e.input(t, cmd)
	probe := plain
	probe.TaskID = ""
	probeID, err := Queue(ctx, e.s, probe, 0, "probe", e.clock)
	if err != nil {
		t.Fatal(err)
	}
	triagedID, err := Queue(ctx, e.s, e.triagedInput(t, cmd), 0, "task gate", e.clock)
	if err != nil {
		t.Fatal(err)
	}
	if triagedID == probeID {
		t.Fatalf("the triaged gate joined command %d of an untriaged gate of the same tree and fingerprint; want its own", probeID)
	}
	again, err := Queue(ctx, e.s, e.triagedInput(t, cmd), 0, "task gate", e.clock)
	if err != nil {
		t.Fatal(err)
	}
	if again != triagedID {
		t.Fatalf("the same triaged gate queued command %d; want it to join %d", again, triagedID)
	}
}

func TestGateWithNoRecordPassRecordsNoPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t)
	cmd, _ := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	in.NoRecordPass = true
	out, err := RunQueued(ctx, e.d, e.queueAndClaim(t, in))
	if err != nil || out.Status != store.CommandDone {
		t.Fatalf("outcome = %+v, %v; want done", out, err)
	}
	if _, ok, err := e.s.PassedGate(ctx, e.tree(t, e.head), in.Fingerprint); err != nil || ok {
		t.Fatalf("gate_results: ok=%v err=%v; want no pass recorded", ok, err)
	}
}

// busyProbe reads a load far above any limit.
type busyProbe struct{}

func (busyProbe) Load1() (float64, error)         { return 1000, nil }
func (busyProbe) Memory() (sysload.Memory, error) { return sysload.Memory{}, nil }
func (busyProbe) CPUs() int                       { return 1 }

func TestGateWithNoLoadWaitRunsUnderLoad(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "") // the explicit limit applies, not TestMain's override
	ctx := context.Background()
	e := setup(t)
	limit := 1.0
	e.cfg.GateMaxLoad = &limit
	e.cfg.GateLoadWait = config.Duration{Duration: commandTimeout}
	e.d.LoadProbe, e.d.LoadPoll = busyProbe{}, time.Millisecond
	cmd, _ := e.gateCmd(t, 0)
	in := e.input(t, cmd)
	in.NoLoadWait = true
	waited := false
	out, err := RunSpec(ctx, e.d, in, Hooks{Prefix: taskID, LogID: 1, OnLoadWait: func(float64) { waited = true }})
	if err != nil || !out.Result.Passed {
		t.Fatalf("RunSpec = %+v, %v; want a pass", out, err)
	}
	if waited || e.runs(t) != 1 {
		t.Fatalf("waited for the load = %v, runs = %d; want the command run once without a wait", waited, e.runs(t))
	}
}

func TestAwaitedByAttemptIsTrueOnlyForAGateItsQueuerWaitsFor(t *testing.T) {
	t.Parallel()
	enc := func(in Input) json.RawMessage {
		b, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	attempt := enc(Input{Commit: "c", TaskID: "g1/a", Fingerprint: "f", Triage: &TriageInput{Base: "b"}})
	head := enc(Input{Commit: "c", TaskID: "g1/a", Fingerprint: "f", Awaited: true})
	regate := enc(Input{Commit: "c", TaskID: "g1/a", Fingerprint: "f"})
	for _, tc := range []struct {
		name string
		c    store.Command
		want bool
	}{
		{"attempt gate", store.Command{Kind: store.CommandGate, TaskID: "g1/a", Input: attempt}, true},
		{"awaited head gate", store.Command{Kind: store.CommandGate, TaskID: "g1/a", Input: head}, true},
		{"keeper re-gate", store.Command{Kind: store.CommandGate, TaskID: "g1/a", Input: regate}, false},
		{"unreadable input", store.Command{Kind: store.CommandGate, TaskID: "g1/a", Input: json.RawMessage("{")}, false},
		{"not a gate", store.Command{Kind: store.CommandCIFix, TaskID: "g1/a", Input: attempt}, false},
	} {
		if got := AwaitedByAttempt(tc.c); got != tc.want {
			t.Errorf("%s: AwaitedByAttempt = %v, want %v", tc.name, got, tc.want)
		}
	}
}
