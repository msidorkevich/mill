package tui

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tuiReposPoll is the injected poll interval of these tests.
const tuiReposPoll = 5 * time.Millisecond

// tuiReposFix is an unscoped store with goals of three repositories: g1 in alpha (task a,
// verified), g2 in beta (task v verified with a worktree and a log, task g running its gate)
// and g3 in a repository whose root is gone (task x, verified, with a worktree).
type tuiReposFix struct {
	s                  *store.Store
	alpha, beta, gone  string
	start              string // the start repository's root
	betaLog, startLogs string
}

func tuiReposStore(t *testing.T) *tuiReposFix {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	f := &tuiReposFix{alpha: filepath.Join(tmp, "alpha"), beta: filepath.Join(tmp, "beta"),
		gone: filepath.Join(tmp, "gone"), start: filepath.Join(tmp, "start")}
	for _, d := range []string{f.alpha, f.beta, f.start} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s, err := store.Open(ctx, filepath.Join(tmp, "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	f.s = s
	// Each goal is created unassigned, then AssignRepo gives it (and its tasks) a repository.
	goal := func(title, root string, tasks ...string) {
		t.Helper()
		g, err := s.CreateGoal(ctx, title, nil)
		if err != nil {
			t.Fatal(err)
		}
		var specs []taskspec.Spec
		for _, id := range tasks {
			specs = append(specs, spec(id))
		}
		if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: title, Tasks: specs}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AssignRepo(ctx, store.Repo{Root: root}); err != nil {
			t.Fatal(err)
		}
	}
	goal("Alpha goal", f.alpha, "a")
	goal("Beta goal", f.beta, "v", "g")
	goal("Gone goal", f.gone, "x")
	for _, id := range []string{"g1/a", "g2/v", "g3/x"} {
		if _, err := s.StartAttempt(ctx, id, 1, "implementer"); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskVerified)
	}
	// g2/v: a worktree and an agent log recorded relative to beta's root.
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "g2/v", Name: "mill/g2/v", Base: "master", Worktree: "wt/v"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "g3/x", Name: "mill/g3/x", Base: "master", Worktree: filepath.Join(f.gone, "wt/x")}); err != nil {
		t.Fatal(err)
	}
	atts, err := s.Attempts(ctx, "g2/v")
	if err != nil {
		t.Fatal(err)
	}
	f.betaLog = filepath.Join(".mill", "runs", "g2", "v", "a1", "stream.jsonl")
	if err := s.SetAttemptProcess(ctx, atts[0].ID, 0, "claude", f.betaLog); err != nil {
		t.Fatal(err)
	}
	tuiReposWrite(t, filepath.Join(f.beta, f.betaLog),
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"beta.go"}}]}}`+"\n")
	// g2/g runs its gate; beta's gate log has its last line, the start repository has another.
	if err := s.SetTaskStatus(ctx, "g2/g", store.TaskRunning, store.PhaseGate, ""); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "g2/g", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "done", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	tuiReposWrite(t, filepath.Join(project.PathsAt(f.beta).Runs, "g2/g", "a1", "gate-0.log"), "FAIL beta-pkg\n")
	tuiReposWrite(t, filepath.Join(project.PathsAt(f.start).Runs, "g2/g", "a1", "gate-0.log"), "FAIL start-pkg\n")
	return f
}

func tuiReposWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tuiReposRig is a model over a tuiReposFix with a fake runner and a recorder for the shell o
// opens.
type tuiReposRig struct {
	m     *Model
	f     *FakeRunner
	shell *[]string // the directories of the shells o opened
}

func tuiReposModel(t *testing.T, fx *tuiReposFix, items []needs.Item) *tuiReposRig {
	t.Helper()
	r := &tuiReposRig{f: NewFakeRunner(), shell: &[]string{}}
	r.m = New(Options{
		Store:    fx.s,
		Paths:    project.PathsAt(fx.start),
		Runner:   r.f,
		Now:      func() time.Time { return clock.Add(time.Minute) },
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		ShellCmd: func(_, dir string) *exec.Cmd {
			*r.shell = append(*r.shell, dir)
			return exec.Command("true")
		},
		Needs:        func(context.Context) ([]needs.Item, error) { return items, nil },
		PollInterval: tuiReposPoll,
	})
	r.m.Update(tea.WindowSizeMsg{Width: 400, Height: 60})
	tuiReposTick(t, r.m)
	return r
}

// tuiReposTick waits for the model's poll tick (PollInterval) and feeds it to the model.
func tuiReposTick(t *testing.T, m *Model) {
	t.Helper()
	got := make(chan tea.Msg, 1)
	go func() { got <- m.tick()() }()
	select {
	case msg := <-got:
		m.Update(msg)
	case <-time.After(5 * time.Second):
		t.Fatal("no poll tick within 5s")
	}
}

// tuiReposRun runs cmd and the commands its messages lead to, feeding every message to the
// model, as the Bubble Tea loop would. Ticks are not followed.
func tuiReposRun(m *Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			tuiReposRun(m, c)
		}
	case tickMsg, nil:
	default:
		_, next := m.Update(msg)
		tuiReposRun(m, next)
	}
}

// tuiReposSelectGoal selects goal id in the Goals pane (focused).
func tuiReposSelectGoal(t *testing.T, r *tuiReposRig, id string) {
	t.Helper()
	r.m.focus = paneGoals
	for range len(r.m.snap.Goals) {
		press(r.m, "up")
	}
	for range len(r.m.snap.Goals) {
		if g, _ := r.m.goals.selected(); g.ID == id {
			return
		}
		press(r.m, "down")
	}
	t.Fatalf("goal %s is not in the Goals pane", id)
}

// tuiReposSelectTask selects task id of its goal in the focused Tasks pane.
func tuiReposSelectTask(t *testing.T, r *tuiReposRig, id string) {
	t.Helper()
	goal, _ := store.SplitTaskID(id)
	tuiReposSelectGoal(t, r, goal)
	press(r.m, "tab")
	for range len(r.m.tasks.rows) {
		if r.m.tasks.SelectedTask() == id {
			return
		}
		press(r.m, "down")
	}
	t.Fatalf("task %s is not in the Tasks pane", id)
}

// tuiReposLastStart returns the last call, which must be a Start or a StartDetached.
func tuiReposLastStart(t *testing.T, f *FakeRunner) FakeCall {
	t.Helper()
	calls := f.Calls()
	if len(calls) == 0 || (calls[len(calls)-1].Method != "Start" && calls[len(calls)-1].Method != "StartDetached") {
		t.Fatalf("the last call is not a Start: %+v", calls)
	}
	return calls[len(calls)-1]
}

func TestTUIReposGoalsPaneShowsEachGoalsRepository(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	r := tuiReposModel(t, fx, nil)
	lines := dashLines(r.m)
	for _, want := range []string{"g1    alpha ○ approved", "g2    beta  ○ approved", "g3    gone  ○ approved"} {
		if dashLineWith(lines, want) < 0 {
			t.Errorf("the Goals pane lacks %q:\n%s", want, screen(r.m))
		}
	}
	if dashLineWith(lines, "Alpha goal") < 0 || dashLineWith(lines, "Beta goal") < 0 {
		t.Errorf("the Goals pane lacks the titles:\n%s", screen(r.m))
	}
	// The task detail names the full path of the repository and reads the task there.
	tuiReposSelectTask(t, r, "g2/v")
	tuiReposRun(r.m, press(r.m, "enter"))
	if !strings.Contains(screen(r.m), "repository: "+fx.beta) {
		t.Errorf("the detail lacks the repository path %s:\n%s", fx.beta, screen(r.m))
	}
	calls := r.f.Calls()
	if len(calls) == 0 {
		t.Fatal("the detail ran no capture")
	}
	for _, c := range calls {
		if c.Method != "Capture" || c.Dir != fx.beta {
			t.Errorf("detail call %s %v ran in %q, want %s", c.Method, c.Args, c.Dir, fx.beta)
		}
	}
}

func TestTUIReposActionKeysRunInSelectedGoalsRepository(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	items := []needs.Item{{Kind: needs.KindMerge, GoalID: "g2", TaskID: "g2/v", What: "merge", Key: "m", Repo: fx.beta}}
	r := tuiReposModel(t, fx, items)
	for _, tc := range []struct {
		goal, key string
		dir       string
		args      string
	}{
		{"g1", "R", fx.alpha, "run g1"},
		{"g2", "R", fx.beta, "run g2"},
		{"g2", "k", fx.beta, "keep g2 --watch"},
		{"g1", "m", fx.alpha, "sync"},
	} {
		tuiReposSelectGoal(t, r, tc.goal)
		press(r.m, tc.key)
		c := tuiReposLastStart(t, r.f)
		if c.Dir != tc.dir || strings.Join(c.Args, " ") != tc.args {
			t.Errorf("%s on %s: ran %v in %q, want %q in %s", tc.key, tc.goal, c.Args, c.Dir, tc.args, tc.dir)
		}
		if want := filepath.Join(tc.dir, ".mill", "runs", tc.goal+"-run.log"); tc.key == "R" && c.LogPath != want {
			t.Errorf("R on %s logs to %q, want %s", tc.goal, c.LogPath, want)
		}
	}
	tuiReposSelectTask(t, r, "g2/v")
	press(r.m, "a")
	if c := tuiReposLastStart(t, r.f); c.Dir != fx.beta || strings.Join(c.Args, " ") != "review approve g2/v" {
		t.Errorf("a on g2/v ran %v in %q, want review approve g2/v in %s", c.Args, c.Dir, fx.beta)
	}
	press(r.m, "tab") // Needs you: the merge item of beta
	press(r.m, "m")
	if c := tuiReposLastStart(t, r.f); c.Dir != fx.beta || strings.Join(c.Args, " ") != "sync" {
		t.Errorf("m on beta's item ran %v in %q, want sync in %s", c.Args, c.Dir, fx.beta)
	}
	if s := actStatus(r.m); s != "" {
		t.Errorf("status line = %q, want none", s)
	}
}

func TestTUIReposActionOnGoalWithoutRepositoryRunsInStartRepository(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t)) // goals without a recorded repository
	actSelectGoal(t, r, "g1")
	press(r.m, "R")
	if c := tuiReposLastStart(t, r.f); c.Dir != r.m.opts.Paths.Root {
		t.Errorf("R ran in %q, want the start repository %s", c.Dir, r.m.opts.Paths.Root)
	}
}

func TestTUIReposExecRunnerRunsInCallDirOrStartRepository(t *testing.T) {
	t.Parallel()
	pwd, err := exec.LookPath("pwd")
	if err != nil {
		t.Skip("no pwd binary")
	}
	start, other := t.TempDir(), t.TempDir()
	r := &ExecRunner{Exe: pwd, Dir: start}
	for dir, want := range map[string]string{other: other, "": start} {
		out, _, code, err := r.Capture(context.Background(), dir, []string{"-P"})
		if err != nil || code != 0 {
			t.Fatalf("pwd in %q: code %d, %v", dir, code, err)
		}
		real, err := filepath.EvalSymlinks(want)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(out); got != real {
			t.Errorf("Capture in %q ran in %s, want %s", dir, got, real)
		}
	}
}

func TestTUIReposOpenAndLogsUseSelectedGoalsRepositoryPaths(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	r := tuiReposModel(t, fx, nil)
	// The running gate's last line comes from beta's runs, not the start repository's.
	tuiReposSelectGoal(t, r, "g2")
	lines := dashLines(r.m)
	// The running attempt's latest action is read from beta's log, recorded relative to beta.
	if dashLineWith(lines, " v ", "Read beta.go") < 0 {
		t.Errorf("the latest action of g2/v is not from beta's log:\n%s", screen(r.m))
	}
	if dashLineWith(lines, " g ", "FAIL beta-pkg (") < 0 || dashLineWith(lines, "start-pkg") >= 0 {
		t.Errorf("the gate line of g2/g is not beta's:\n%s", screen(r.m))
	}
	tuiReposSelectTask(t, r, "g2/v")
	cmd := press(r.m, "o")
	if cmd == nil {
		t.Fatalf("o returned no command; status %q", actStatus(r.m))
	}
	if want := filepath.Join(fx.beta, "wt", "v"); len(*r.shell) != 1 || (*r.shell)[0] != want {
		t.Errorf("o opened shells in %v, want %s", *r.shell, want)
	}
	tuiReposRun(r.m, press(r.m, "l"))
	if !strings.Contains(screen(r.m), "Read beta.go") {
		t.Errorf("the log view lacks beta's log %s:\n%s", filepath.Join(fx.beta, fx.betaLog), screen(r.m))
	}
}

func TestTUIReposActionOnGoneRepositoryRunsNothingAndSaysWhy(t *testing.T) {
	t.Parallel()
	fx := tuiReposStore(t)
	r := tuiReposModel(t, fx, nil)
	why := "repository " + fx.gone + " no longer exists"
	for _, key := range []string{"R", "k"} {
		tuiReposSelectGoal(t, r, "g3")
		press(r.m, key)
		if s := actStatus(r.m); !strings.Contains(s, actionVerbs[key]+" g3: "+why) && !strings.Contains(s, "keep g3: "+why) {
			t.Errorf("%s on g3: status = %q, want it to say %q", key, s, why)
		}
	}
	for _, key := range []string{"a", "x", "o", "l"} {
		tuiReposSelectTask(t, r, "g3/x")
		press(r.m, key)
		if s := actStatus(r.m); !strings.Contains(s, "g3/x: "+why) {
			t.Errorf("%s on g3/x: status = %q, want it to say %q", key, s, why)
		}
		if r.m.overlay != overlayNone {
			t.Errorf("%s on g3/x opened an overlay", key)
		}
	}
	if calls := r.f.Calls(); len(calls) != 0 {
		t.Errorf("actions on the gone repository ran %+v, want nothing", calls)
	}
	if len(*r.shell) != 0 {
		t.Errorf("o opened shells %v, want none", *r.shell)
	}
}
