package pipeline_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// mctcAChecks is task a's check: it passes alone but fails once b's b.txt is merged in.
const mctcAChecks = "test ! -f b.txt"

// mctcSetup creates a temporary git repo and a goal with tasks a (adds a.txt, check
// mctcAChecks) and b (adds b.txt, check `true`), with no merge_check_cmd, on the fake runner
// with millisecond gate-slot polls. taskChecks sets merge_check_task_checks.
func mctcSetup(t *testing.T, taskChecks bool) *mergeCheckEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Run(ctx, root, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/runs/\n.mill/mill.db*\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "initial"); err != nil {
		t.Fatal(err)
	}
	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	checks := map[string][]string{"a": {mctcAChecks}, "b": {"true"}}
	pl := plan.Plan{Goal: "goal", Assumptions: []string{}}
	for _, id := range []string{"a", "b"} {
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
			Acceptance: []string{"works"}, Checks: checks[id], Owns: []string{}, Size: "S", DependsOn: []string{}})
	}
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	script := runner.FakeScript{Tasks: map[string]runner.Script{
		store.TaskID(g.ID, "a"): mcTask(map[string]string{"a.txt": "a\n"}),
		store.TaskID(g.ID, "b"): mcTask(map[string]string{"b.txt": "b\n"}),
	}}

	cfg := config.Default()
	cfg.CheckCmd = "true"
	cfg.MergeCheckCmd = ""
	cfg.MergeCheckTaskChecks = taskChecks
	cfg.GateCheckBase = false
	cfg.OwnsPolicy = "off"
	cfg.WorktreeRoot = t.TempDir()
	cfg.GateTimeout = config.Duration{Duration: testenv.HangLimit(t)} // the gates must pass, however slow the machine
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	cfg.Budget.Task = budget.Limits{}
	cfg.GateMaxLoad = new(float64) // gate_max_load 0: the gates never wait on the real machine's load
	out := &mergeCheckBuf{}
	p := &pipeline.Pipeline{Store: s, Runner: runner.NewFake(script), Host: host.NewExec(), Cfg: cfg,
		Paths: paths, Home: t.TempDir(), Out: out, GateSlotPoll: time.Millisecond}
	pipeline.PipelineGateExecutor(t, p)
	return &mergeCheckEnv{p: p, s: s, out: out, root: root, goal: g.ID}
}

func TestMergeCheckTaskChecksReopensTaskWhenSiblingCheckFailsMerged(t *testing.T) {
	t.Parallel()
	e := mctcSetup(t, true)
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}
	out := e.run(t, "b")
	if out.Status != pipeline.OutcomeReopened {
		t.Fatalf("b outcome = %+v, want %s\n%s", out, pipeline.OutcomeReopened, e.out)
	}
	if got := e.status(t, "a").Status; got != store.TaskVerified {
		t.Errorf("a = %s, want verified", got)
	}
	b := e.status(t, "b")
	if b.Status != store.TaskPending || !strings.Contains(b.Reason, e.id("a")) {
		t.Fatalf("b = %s (%q), want pending naming %s", b.Status, b.Reason, e.id("a"))
	}
	findings, err := pipeline.LastFindings(context.Background(), e.s, e.id("b"))
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings = %+v, want 1", findings)
	}
	if f := findings[0]; f.Source != "merge-check" || !strings.Contains(f.Issue, e.id("a")) ||
		!strings.Contains(f.Issue, "`"+mctcAChecks+"`") || !strings.Contains(f.Issue, "exit 1") {
		t.Errorf("finding = %+v, want source merge-check naming %s and the failing check `%s`", f, e.id("a"), mctcAChecks)
	}
	evs := e.events(t, "b", pipeline.MergeCheckFailedEvent)
	if len(evs) != 1 || !strings.Contains(string(evs[0]), e.id("a")) || !strings.Contains(string(evs[0]), `"cmd":"`+mctcAChecks+`"`) {
		t.Errorf("merge-check-failed events = %s, want one naming %s and the failing check", evs, e.id("a"))
	}
	// b's own check comes after a's in the command list: b's checks first, then the sibling's.
	if want := e.id("b") + " a1 merge check with " + e.id("a") + ": true && " + mctcAChecks; !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
	e.assertNoMergeCheckWorktree(t)
}

func TestMergeCheckTaskChecksOffLeavesTaskVerified(t *testing.T) {
	t.Parallel()
	e := mctcSetup(t, false)
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a = %+v, want verified\n%s", out, e.out)
	}
	if out := e.run(t, "b"); out.Status != store.TaskVerified {
		t.Fatalf("b outcome = %+v, want verified\n%s", out, e.out)
	}
	for _, id := range []string{"a", "b"} {
		if got := e.status(t, id).Status; got != store.TaskVerified {
			t.Errorf("%s = %s, want verified", id, got)
		}
	}
	if strings.Contains(e.out.String(), "merge check") {
		t.Errorf("a merge check ran with merge_check_task_checks off and merge_check_cmd empty:\n%s", e.out)
	}
	if len(e.events(t, "b", pipeline.MergeCheckFailedEvent)) != 0 {
		t.Error("b has a merge-check-failed event")
	}
}
