package pipeline_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/taskmove"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

type followEnv struct {
	p    *pipeline.Pipeline
	s    *store.Store
	fake *runner.Fake
	out  *bytes.Buffer
	root string
}

// followCheck fails, printing parent-broke-b, while a.txt says broken and b.txt does not say
// fixed.
const followCheck = `if grep -q broken a.txt && ! grep -q fixed b.txt 2>/dev/null; then echo parent-broke-b; exit 1; fi`

// followSetup creates a temporary repo with goal g1 of tasks a and b (b depends on a) on the
// fake runner playing the per-task scripts, and runs both until they are verified.
func followSetup(t *testing.T, scripts map[string]runner.Script) *followEnv {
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
	for name, content := range map[string]string{"README": "hi\n", ".gitignore": ".mill/runs/\n.mill/mill.db*\n"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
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
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	pl := plan.Plan{Goal: "goal", Assumptions: []string{}}
	for _, id := range []string{"a", "b"} {
		deps := []string{}
		if id == "b" {
			deps = []string{"a"}
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
			Acceptance: []string{"works"}, Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: deps})
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.CheckCmd = followCheck
	cfg.WorktreeRoot = t.TempDir()
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	cfg.GateTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	cfg.Budget.Task = budget.Limits{}
	cfg.GateCheckBase = false
	tasks := map[string]runner.Script{}
	for id, sc := range scripts {
		tasks[g.ID+"/"+id] = sc
	}
	fake := runner.NewFake(runner.FakeScript{Tasks: tasks})
	out := &bytes.Buffer{}
	p := &pipeline.Pipeline{Store: s, Runner: fake, Host: host.NewExec(), Cfg: cfg, Paths: paths, Home: t.TempDir(), Out: out}
	p.LoadProbe = sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	p.LoadPoll = time.Millisecond
	pipeline.PipelineGateExecutor(t, p)
	e := &followEnv{p: p, s: s, fake: fake, out: out, root: root}
	for _, id := range []string{"g1/a", "g1/b"} {
		o, err := p.Run(ctx, id)
		if err != nil || o.Status != store.TaskVerified {
			t.Fatalf("run %s: %+v, %v\n%s", id, o, err, out)
		}
	}
	return e
}

func followImpl(files map[string]string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary":"wrote files","files_changed":[],"notes":""}`), Files: files}
}

func followPass() runner.Step {
	return runner.Step{Output: json.RawMessage(`{"verdict":"pass","summary":"fine","findings":[]}`)}
}

// followNewParentHead rewrites task a's commit so that a.txt holds body: a's branch gets a new
// head that does not contain the old one. It returns the old and the new head.
func followNewParentHead(t *testing.T, e *followEnv, body string) (string, string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(br.Worktree, "a.txt"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// An explicit identity: the test must not depend on the machine's git configuration.
	if _, err := gitx.Run(ctx, br.Worktree, "-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false",
		"commit", "-q", "--no-verify", "-a", "--amend", "-m", "mill: g1/a attempt 2"); err != nil {
		t.Fatal(err)
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return br.HeadSHA, head
}

// followMove moves a task with taskmove.Move and the resolver, as the scheduler does.
func followMove(e *followEnv) pipeline.FollowMove {
	return func(ctx context.Context, t store.Task) (pipeline.FollowMoved, error) {
		rv := &taskmove.Resolver{Pipeline: e.p, Out: e.out, Who: "follow"}
		r, err := taskmove.Move(ctx, e.s, e.p.Cfg, e.p.Paths, t, rv)
		mv := pipeline.FollowMoved{OntoSHA: r.OntoSHA, OldStart: r.OldStart, NewStart: r.NewStart,
			OldHead: r.OldHead, NewHead: r.NewHead, UpToDate: r.UpToDate, Resolved: r.Resolved}
		var be *taskmove.BlockedError
		if errors.As(err, &be) {
			mv.Failed = be.Reason
			return mv, nil
		}
		return mv, err
	}
}

func followRun(t *testing.T, e *followEnv) pipeline.Outcome {
	t.Helper()
	o, err := e.p.Follow(context.Background(), "g1/b", followMove(e))
	if err != nil {
		t.Fatalf("Follow: %v\n%s", err, e.out)
	}
	return o
}

func followCalls(e *followEnv, id string, role runner.Role) []runner.Request {
	var out []runner.Request
	for _, c := range e.fake.Calls() {
		if c.TaskID == id && c.Role == role {
			out = append(out, c)
		}
	}
	return out
}

func followTask(t *testing.T, e *followEnv, id string) store.Task {
	t.Helper()
	task, err := e.s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func followApprove(t *testing.T, e *followEnv, id string) {
	t.Helper()
	ctx := context.Background()
	n, err := e.s.MaxAttemptN(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.ApproveTask(ctx, id, n); err != nil {
		t.Fatal(err)
	}
}

// followAssertOn checks that b's branch holds newParent and not oldParent.
func followAssertOn(t *testing.T, e *followEnv, oldParent, newParent string) store.Branch {
	t.Helper()
	ctx := context.Background()
	br, err := e.s.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if br.StartSHA != newParent {
		t.Fatalf("b starts at %s, want the new parent head %s", br.StartSHA, newParent)
	}
	if ok, err := gitx.IsAncestor(ctx, e.root, newParent, br.HeadSHA); err != nil || !ok {
		t.Fatalf("b's head lacks the new parent head (%v, %v)", ok, err)
	}
	if ok, err := gitx.IsAncestor(ctx, e.root, oldParent, br.HeadSHA); err != nil || ok {
		t.Fatalf("b's head still holds the parent's old head (%v, %v)", ok, err)
	}
	return br
}

func TestFollowMovesOntoNewParentHeadWithoutImplementer(t *testing.T) {
	t.Parallel()
	e := followSetup(t, map[string]runner.Script{
		"a": {runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\n"})}, runner.RoleVerifier: {followPass()}},
		"b": {runner.RoleImplementer: {followImpl(map[string]string{"b.txt": "b\n"})}, runner.RoleVerifier: {followPass(), followPass()}},
	})
	followApprove(t, e, "g1/b")
	oldA, newA := followNewParentHead(t, e, "a2\n")
	o := followRun(t, e)
	if o.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", o, e.out)
	}
	followAssertOn(t, e, oldA, newA)
	if n := len(followCalls(e, "g1/b", runner.RoleImplementer)); n != 1 {
		t.Fatalf("b's implementer ran %d time(s), want 1 (none after the follow)", n)
	}
	if n := len(followCalls(e, "g1/b", runner.RoleVerifier)); n != 2 {
		t.Fatalf("b's verifier ran %d time(s), want 2 (once after the follow)", n)
	}
	if !strings.Contains(e.out.String(), "g1/b a2 follow ") {
		t.Fatalf("log lacks the gate-only follow attempt:\n%s", e.out)
	}
	task := followTask(t, e, "g1/b")
	if !task.Approved || task.ApprovedAttempt != 2 {
		t.Fatalf("b approved = %v at attempt %d, want kept at attempt 2: its own patch is unchanged", task.Approved, task.ApprovedAttempt)
	}
	evs, err := e.s.TaskEvents(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, ev := range evs {
		if ev.Kind != pipeline.FollowedEvent {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d["old_parent_head"] != oldA || d["new_parent_head"] != newA {
			t.Fatalf("task-followed = %v, want old %s and new %s", d, oldA, newA)
		}
		found = true
	}
	if !found {
		t.Fatalf("no %s event among %+v", pipeline.FollowedEvent, evs)
	}
}

func TestFollowGateFailureStartsImplementerWithFindings(t *testing.T) {
	t.Parallel()
	e := followSetup(t, map[string]runner.Script{
		"a": {runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\n"})}, runner.RoleVerifier: {followPass()}},
		"b": {
			runner.RoleImplementer: {followImpl(map[string]string{"b.txt": "b\n"}), followImpl(map[string]string{"b.txt": "fixed\n"})},
			runner.RoleVerifier:    {followPass(), followPass()},
		},
	})
	oldA, newA := followNewParentHead(t, e, "broken\n")
	o := followRun(t, e)
	if o.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", o, e.out)
	}
	followAssertOn(t, e, oldA, newA)
	calls := followCalls(e, "g1/b", runner.RoleImplementer)
	if len(calls) != 2 {
		t.Fatalf("b's implementer ran %d time(s), want 2 (once after the failed gate)\n%s", len(calls), e.out)
	}
	if !strings.Contains(calls[1].Prompt, "parent-broke-b") {
		t.Fatalf("implementer prompt after the follow lacks the gate's findings:\n%s", calls[1].Prompt)
	}
}

func TestFollowConflictRunsResolverNotImplementer(t *testing.T) {
	t.Parallel()
	e := followSetup(t, map[string]runner.Script{
		"a": {runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\n"})}, runner.RoleVerifier: {followPass()}},
		"b": {
			runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\nb\n"})},
			runner.RoleResolver: {{
				Output: json.RawMessage(`{"summary":"kept both","resolved":["a.txt"]}`),
				Files:  map[string]string{"a.txt": "a2\nb\n"},
			}},
			runner.RoleVerifier: {followPass(), followPass(), followPass()},
		},
	})
	followApprove(t, e, "g1/b")
	oldA, newA := followNewParentHead(t, e, "a2\n")
	o := followRun(t, e)
	if o.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", o, e.out)
	}
	followAssertOn(t, e, oldA, newA)
	if n := len(followCalls(e, "g1/b", runner.RoleResolver)); n != 1 {
		t.Fatalf("resolver ran %d time(s), want 1", n)
	}
	if n := len(followCalls(e, "g1/b", runner.RoleImplementer)); n != 1 {
		t.Fatalf("b's implementer ran %d time(s), want 1 (none after the resolved follow)", n)
	}
	if task := followTask(t, e, "g1/b"); task.Approved {
		t.Fatalf("b is still approved, but its own patch changed in the resolved move")
	}
}

func TestFollowFailedResolverStartsImplementer(t *testing.T) {
	t.Parallel()
	e := followSetup(t, map[string]runner.Script{
		"a": {runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\n"})}, runner.RoleVerifier: {followPass()}},
		"b": {
			runner.RoleImplementer: {followImpl(map[string]string{"a.txt": "a\nb\n"}), followImpl(map[string]string{"b.txt": "b\n"})},
			// The second run is the rebase of the implementer's attempt before its gate.
			runner.RoleResolver: {
				{Output: json.RawMessage(`{"summary":"cannot","resolved":[]}`)},
				{Output: json.RawMessage(`{"summary":"kept both","resolved":["a.txt"]}`), Files: map[string]string{"a.txt": "a2\nb\n"}},
			},
			runner.RoleVerifier: {followPass(), followPass()},
		},
	})
	followNewParentHead(t, e, "a2\n")
	o := followRun(t, e)
	if n := len(followCalls(e, "g1/b", runner.RoleResolver)); n != 2 {
		t.Fatalf("resolver ran %d time(s), want 2 (the failed move and the attempt's rebase)\n%s", n, e.out)
	}
	calls := followCalls(e, "g1/b", runner.RoleImplementer)
	if len(calls) != 2 {
		t.Fatalf("b's implementer ran %d time(s), want 2 (once after the failed resolver); outcome %+v\n%s", len(calls), o, e.out)
	}
	if !strings.Contains(calls[1].Prompt, "moving the branch onto the new head of its dependency failed") {
		t.Fatalf("implementer prompt lacks the failed move:\n%s", calls[1].Prompt)
	}
}
