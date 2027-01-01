package restack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	restackEngTask     = "g1/a"
	restackEngOriginal = "a\nb\nc\n"
	restackEngTaskSide = "a\nb task\nc\n"
	restackEngMainSide = "a\nb main\nc\n"
	restackEngResolved = "a\nb main task\nc\n"
	restackEngSuffix   = "the branch is unchanged; run `mill keep` or `mill run --retry-blocked` to try again"
)

type restackEngEnv struct {
	o     Options
	fake  *runner.Fake
	out   *bytes.Buffer
	root  string
	wt    string
	base  string // the commit the task started from
	head  string // the task's head before the move
	gates int    // gate runs
}

func restackEngGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func restackEngCommit(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	restackEngGit(t, dir, "add", name)
	restackEngGit(t, dir, "commit", "-q", "-m", msg)
	return restackEngGit(t, dir, "rev-parse", "HEAD")
}

// restackTmpl is the repository restackEngSetup starts from: main with shared.txt committed.
var restackTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root := dir
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "shared.txt"), []byte(restackEngOriginal), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", ".gitignore"},
		{"add", "shared.txt"},
		{"commit", "-q", "-m", "init"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

// restackEngSetup creates a repo and a goal with one verified task g1/a, whose branch changes
// the second line of shared.txt. The gate passes when gatePasses is set.
func restackEngSetup(t *testing.T, script runner.Script, gatePasses bool) *restackEngEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root := restackTmpl.Copy(t)
	base := restackEngGit(t, root, "rev-parse", "HEAD")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "restack", Tasks: []taskspec.Spec{{ID: "a", Title: "Task a", Kind: "implement", Spec: "change b",
		Acceptance: []string{"b says task"}, Owns: []string{}, Size: "S"}}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "restack", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}

	wt := filepath.Join(t.TempDir(), "a")
	name := "mill/" + restackEngTask
	restackEngGit(t, root, "worktree", "add", "-q", "-b", name, wt, base)
	head := restackEngCommit(t, wt, "shared.txt", restackEngTaskSide, "work on a")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: restackEngTask, Name: name, Base: "main", BaseSHA: base, StartSHA: base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if aid, err := s.StartAttempt(ctx, restackEngTask, 1, "implementer"); err != nil {
		t.Fatal(err)
	} else if err := s.FinishAttempt(ctx, aid, "ok", budget.Usage{InputTokens: 10, CostUSD: 1}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, restackEngTask, store.TaskVerified)

	cfg := config.Default()
	cfg.CheckCmd = "true"
	cfg.WorktreeRoot = t.TempDir()
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	cfg.Budget.Task = budget.Limits{}
	cfg.Budget.Goal = budget.Limits{}
	fake := runner.NewFake(script)
	out := &bytes.Buffer{}
	p := &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: s, Runner: fake, Host: host.NewExec(), Cfg: cfg, Paths: paths, Home: t.TempDir(), Out: out}
	e := &restackEngEnv{fake: fake, out: out, root: root, wt: wt, base: base, head: head}
	e.o = Options{Pipeline: p, Store: s, Cfg: cfg, Origin: store.OriginResolve, Verify: true,
		Claims: &claimwork.Worker{Store: s, Out: out, Cfg: cfg, Paths: paths, Who: "restack", Verb: "restacked"},
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			e.gates++
			if gatePasses {
				return gate.Result{Passed: true}, nil
			}
			return gate.Result{Passed: false, Commands: []gate.CmdResult{{Cmd: "make check", Exit: 1, Tail: "FAIL"}}}, nil
		}}
	return e
}

// restackEngMoveMain commits content as name on main and returns the new main head.
func (e *restackEngEnv) restackEngMoveMain(t *testing.T, name, content string) string {
	t.Helper()
	return restackEngCommit(t, e.root, name, content, "main moves "+name)
}

func (e *restackEngEnv) restackEngMove(t *testing.T, onto string) Result {
	t.Helper()
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Move(ctx, e.o, tk, br, Target{Onto: "main", OntoSHA: onto})
	if err != nil {
		t.Fatalf("Move: %v\nlog:\n%s", err, e.out)
	}
	return res
}

func (e *restackEngEnv) restackEngCalls(role runner.Role) int {
	n := 0
	for _, c := range e.fake.Calls() {
		if c.Role == role {
			n++
		}
	}
	return n
}

// restackEngEvents returns the data of the task's task-restacked events.
func (e *restackEngEnv) restackEngEvents(t *testing.T) []map[string]string {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, ev := range evs {
		if ev.Kind != "task-restacked" {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// restackEngAssertUnchanged checks the branch is back at its old head, with no rebase in
// progress and a clean worktree.
func (e *restackEngEnv) restackEngAssertUnchanged(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if head := restackEngGit(t, e.wt, "rev-parse", "HEAD"); head != e.head {
		t.Errorf("head = %s, want the old head %s", head, e.head)
	}
	if br, _ := e.o.Store.GetBranch(ctx, restackEngTask); br.HeadSHA != e.head || br.StartSHA != e.base || br.BaseSHA != e.base {
		t.Errorf("branch row = %+v, want head %s start %s", br, e.head, e.base)
	}
	if in, err := gitx.RebaseInProgress(ctx, e.wt); err != nil || in {
		t.Errorf("rebase in progress = %v, %v", in, err)
	}
	if dirty, err := gitx.HasChanges(ctx, e.wt); err != nil || dirty {
		t.Errorf("worktree dirty = %v, %v", dirty, err)
	}
}

// restackEngAssertBlocked checks the task is restack-blocked from verified with res's reason,
// which contains want and the retry hint and never asks for work by hand.
func (e *restackEngEnv) restackEngAssertBlocked(t *testing.T, res Result, want ...string) {
	t.Helper()
	if !res.Blocked {
		t.Fatalf("result = %+v, want blocked\n%s", res, e.out)
	}
	for _, w := range append(want, "main", restackEngSuffix) {
		if !strings.Contains(res.Reason, w) {
			t.Errorf("reason = %q, want it to contain %q", res.Reason, w)
		}
	}
	if !strings.HasSuffix(res.Reason, restackEngSuffix) || strings.Contains(res.Reason, "by hand") {
		t.Errorf("reason = %q", res.Reason)
	}
	tk, err := e.o.Store.GetTask(context.Background(), restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskVerified || tk.Reason != res.Reason {
		t.Fatalf("task = %s from %q: %q", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
}

func restackEngResolverStep(files map[string]string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary":"kept both sides","resolved":["shared.txt"]}`), Files: files,
		Usage: []budget.Usage{{InputTokens: 50, CostUSD: 0.03}}}
}

func restackEngVerdictStep(v, summary string) runner.Step {
	findings := []any{}
	if v != "pass" {
		findings = append(findings, map[string]any{"source": "verifier", "file": "shared.txt", "issue": summary})
	}
	b, _ := json.Marshal(map[string]any{"verdict": v, "summary": summary, "findings": findings})
	return runner.Step{Output: b}
}

func TestMoveWithoutConflictRecordsOntoAsStartAndAppendsRestackedEvent(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	onto := e.restackEngMoveMain(t, "other.txt", "other\n")

	res := e.restackEngMove(t, onto)
	if res.Blocked || res.Agent || res.UpToDate || res.OldStart != e.base || res.Old.HeadSHA != e.head {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	head := restackEngGit(t, e.wt, "rev-parse", "HEAD")
	br, err := e.o.Store.GetBranch(context.Background(), restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	if head == e.head || br.HeadSHA != head || br.BaseSHA != onto || br.StartSHA != onto || res.New.HeadSHA != head {
		t.Fatalf("branch = %+v, worktree head %s, onto %s", br, head, onto)
	}
	if got := restackEngGit(t, e.wt, "show", "HEAD:shared.txt"); got+"\n" != restackEngTaskSide {
		t.Fatalf("shared.txt = %q", got)
	}
	evs := e.restackEngEvents(t)
	want := map[string]string{"onto": "main", "onto_sha": onto, "old_start": e.base, "new_start": onto, "old_head": e.head, "new_head": head}
	if len(evs) != 1 || fmt.Sprint(evs[0]) != fmt.Sprint(want) {
		t.Fatalf("task-restacked events = %v, want %v", evs, want)
	}
	if len(e.fake.Calls()) != 0 || e.gates != 0 {
		t.Fatalf("agent calls %d, gates %d; want none", len(e.fake.Calls()), e.gates)
	}
}

func TestMoveOfBranchContainingOntoIsUpToDate(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	res := e.restackEngMove(t, e.base)
	if !res.UpToDate || res.Blocked {
		t.Fatalf("result = %+v", res)
	}
	e.restackEngAssertUnchanged(t)
	if len(e.restackEngEvents(t)) != 0 {
		t.Fatalf("events = %v", e.restackEngEvents(t))
	}
}

func TestMoveResolvesConflictOnceAndVerifiesTheResolution(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{store.OriginResolve, store.OriginKeepResolve} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			e := restackEngSetup(t, runner.Script{
				runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
				runner.RoleVerifier: {restackEngVerdictStep("pass", "fine")},
			}, true)
			e.o.Origin = origin
			onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)

			res := e.restackEngMove(t, onto)
			if res.Blocked || !res.Agent {
				t.Fatalf("result = %+v\n%s", res, e.out)
			}
			if e.restackEngCalls(runner.RoleResolver) != 1 || e.restackEngCalls(runner.RoleVerifier) != 1 || e.gates != 1 {
				t.Fatalf("resolver %d, verifier %d, gates %d", e.restackEngCalls(runner.RoleResolver), e.restackEngCalls(runner.RoleVerifier), e.gates)
			}
			ctx := context.Background()
			head := restackEngGit(t, e.wt, "rev-parse", "HEAD")
			br, _ := e.o.Store.GetBranch(ctx, restackEngTask)
			if head == e.head || br.HeadSHA != head || br.BaseSHA != onto || br.StartSHA != onto || res.New.HeadSHA != head {
				t.Fatalf("branch = %+v, worktree head %s", br, head)
			}
			if got := restackEngGit(t, e.wt, "show", "HEAD:shared.txt"); got+"\n" != restackEngResolved {
				t.Fatalf("shared.txt = %q", got)
			}
			atts, err := e.o.Store.Attempts(ctx, restackEngTask)
			if err != nil {
				t.Fatal(err)
			}
			origins := map[string]string{}
			for _, a := range atts {
				if a.N > 1 {
					origins[a.Role] = a.Origin
				}
			}
			if len(origins) != 2 || origins["resolver"] != origin || origins["verifier"] != origin {
				t.Fatalf("attempts = %+v, want a resolver and a verifier attempt of origin %s", atts, origin)
			}
			if tk, _ := e.o.Store.GetTask(ctx, restackEngTask); tk.Status != store.TaskVerified {
				t.Fatalf("status = %s", tk.Status)
			}
		})
	}
}

func TestMoveBlocksAndRestoresBranchWhenResolverFails(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		step runner.Step
		want string
	}{
		"resolver run fails": {runner.Step{Error: "agent crashed"}, "agent crashed"},
		"markers are left":   {restackEngResolverStep(nil), "kept both sides"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := restackEngSetup(t, runner.Script{runner.RoleResolver: {c.step}}, true)
			onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
			res := e.restackEngMove(t, onto)
			e.restackEngAssertBlocked(t, res, c.want, "shared.txt", strx.Short(onto))
			e.restackEngAssertUnchanged(t)
			if e.restackEngCalls(runner.RoleResolver) != 1 || e.restackEngCalls(runner.RoleVerifier) != 0 || e.gates != 0 {
				t.Fatalf("resolver %d, verifier %d, gates %d", e.restackEngCalls(runner.RoleResolver), e.restackEngCalls(runner.RoleVerifier), e.gates)
			}
		})
	}
}

func TestMoveRestoresBranchWhenResolverReturnsError(t *testing.T) {
	t.Parallel()
	// An empty resolver script makes the runner itself fail, so Resolve returns an error.
	e := restackEngSetup(t, runner.Script{}, true)
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	br, err := e.o.Store.GetBranch(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Move(ctx, e.o, tk, br, Target{Onto: "main", OntoSHA: onto})
	if err == nil || !strings.Contains(err.Error(), "run the resolver") {
		t.Fatalf("Move = %+v, %v; want an error naming the resolver run", res, err)
	}
	if res.Blocked || res.Agent {
		t.Fatalf("result = %+v, want neither blocked nor resolved", res)
	}
	e.restackEngAssertUnchanged(t)
	if !gitx.IsWorktreeOn(ctx, e.wt, br.Name) {
		t.Fatalf("worktree %s is not on %s after the failed move", e.wt, br.Name)
	}
	if e.restackEngCalls(runner.RoleResolver) != 1 || e.gates != 0 {
		t.Fatalf("resolver %d, gates %d", e.restackEngCalls(runner.RoleResolver), e.gates)
	}
}

func TestMoveBlocksOnSecondConflictWithoutResolvingAgain(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	// A commit that conflicts with the resolution; the resolver adds it to the rebase, so
	// continuing stops a second time.
	side := filepath.Join(t.TempDir(), "side")
	restackEngGit(t, e.root, "worktree", "add", "-q", "-b", "side", side, e.base)
	restackEngCommit(t, side, "other.txt", "x\n", "side adds other")
	sideSHA := restackEngCommit(t, side, "other.txt", "y\n", "side changes other")
	gitDir := restackEngGit(t, e.wt, "rev-parse", "--absolute-git-dir")
	todo := filepath.Join(gitDir, "rebase-merge", "git-rebase-todo")
	step := restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved, "other.txt": "w\n"})
	step.Shell = fmt.Sprintf("printf 'pick %s\\n' >> '%s'", sideSHA, todo)
	e.fake = runner.NewFake(runner.Script{runner.RoleResolver: {step}})
	e.o.Pipeline.Runner = e.fake
	// The task's own commit adds other.txt too, so picking sideSHA conflicts on it.
	e.head = restackEngCommit(t, e.wt, "other.txt", "w\n", "a adds other")
	br, _ := e.o.Store.GetBranch(context.Background(), restackEngTask)
	br.HeadSHA = e.head
	if err := e.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)

	res := e.restackEngMove(t, onto)
	e.restackEngAssertBlocked(t, res, "a second conflict in the same move", "in other.txt")
	e.restackEngAssertUnchanged(t)
	if n := e.restackEngCalls(runner.RoleResolver); n != 1 {
		t.Fatalf("resolver ran %d times, want once", n)
	}
}

func TestMoveSendsTaskBackWhenVerifierFailsAfterResolution(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
		runner.RoleVerifier: {restackEngVerdictStep("fail", "the resolution drops the task's change")},
	}, true)
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
	res := e.restackEngMove(t, onto)
	e.restackEngAssertUnchanged(t)
	want := "sent back to its implementer: the verifier rejected the rebase onto main: the resolution drops the task's change"
	if !res.Blocked || !res.SentBack || res.Reason != want {
		t.Fatalf("result = %+v, want blocked and sent back with reason %q\n%s", res, want, e.out)
	}
	ctx := context.Background()
	tk, err := e.o.Store.GetTask(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending || tk.RestackBlockedFrom != "" ||
		!strings.HasPrefix(tk.Reason, "the verifier rejected the rebase onto main") {
		t.Fatalf("task = %s from %q: %q, want pending with no restack block", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
	evs, err := e.o.Store.TaskEvents(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	var findings []prompt.Finding
	for _, ev := range evs {
		if ev.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Findings []prompt.Finding `json:"findings"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		findings = append(findings, d.Findings...)
	}
	move := fmt.Sprintf("rebasing onto main at %s: the resolution drops the task's change", strx.Short(onto))
	if len(findings) != 2 || findings[0].Source != "verifier" || findings[0].File != "shared.txt" ||
		findings[1].Source != "verifier" || findings[1].Issue != move {
		t.Fatalf("findings = %+v, want the verifier's finding and %q", findings, move)
	}
	if e.gates != 1 {
		t.Fatalf("gates = %d, want 1", e.gates)
	}
}

func TestMoveBlocksWhenVerifierErrorsAfterResolution(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
		runner.RoleVerifier: {{Error: "the verifier crashed"}},
	}, true)
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
	res := e.restackEngMove(t, onto)
	e.restackEngAssertBlocked(t, res, "the verifier")
	e.restackEngAssertUnchanged(t)
	if res.SentBack {
		t.Fatalf("result = %+v, want a block, not a send-back", res)
	}
}

func TestMoveRestoresBranchWhenGateFailsAfterResolution(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
	}, false)
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
	res := e.restackEngMove(t, onto)
	e.restackEngAssertBlocked(t, res, "the gate", "make check")
	e.restackEngAssertUnchanged(t)
	if e.restackEngCalls(runner.RoleVerifier) != 0 {
		t.Fatalf("verifier ran after a red gate")
	}
}

func TestMoveOverBudgetBlocksWithoutRunningResolver(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{
		runner.RoleResolver: {restackEngResolverStep(map[string]string{"shared.txt": restackEngResolved})},
	}, true)
	// The seeded attempt spent $1, over the task budget.
	e.o.Pipeline.Cfg.Budget.Task = budget.Limits{USD: 0.5}
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)
	res := e.restackEngMove(t, onto)
	e.restackEngAssertBlocked(t, res, "task budget", "shared.txt")
	e.restackEngAssertUnchanged(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none", n)
	}
}

// restackEngSetHead records the task worktree's current head as the branch's head.
func (e *restackEngEnv) restackEngSetHead(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	e.head = restackEngGit(t, e.wt, "rev-parse", "HEAD")
	br, err := e.o.Store.GetBranch(ctx, restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = e.head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

func TestMoveWithoutPipelineRecordsNewHeadAndRestackedEvent(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	e.o.Pipeline = nil
	onto := e.restackEngMoveMain(t, "other.txt", "other\n")

	res := e.restackEngMove(t, onto)
	if res.Blocked || res.Agent || res.UpToDate || res.Conflict != nil {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	head := restackEngGit(t, e.wt, "rev-parse", "HEAD")
	br, err := e.o.Store.GetBranch(context.Background(), restackEngTask)
	if err != nil {
		t.Fatal(err)
	}
	if head == e.head || br.HeadSHA != head || br.StartSHA != onto || br.BaseSHA != onto || res.New.HeadSHA != head {
		t.Fatalf("branch = %+v, worktree head %s, onto %s", br, head, onto)
	}
	if evs := e.restackEngEvents(t); len(evs) != 1 || evs[0]["new_head"] != head {
		t.Fatalf("task-restacked events = %v", evs)
	}
	if e.gates != 0 {
		t.Fatalf("gates = %d, want none", e.gates)
	}
}

func TestMoveWithoutPipelineAppliesNetChangeOfAttemptsThatRevertEachOther(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	e.o.Pipeline = nil
	trailer := "\n\nMill-Task: " + restackEngTask + "\nMill-Attempt: "
	restackEngCommit(t, e.wt, "feat.txt", "feat\n", "mill: attempt 1"+trailer+"1")
	restackEngCommit(t, e.wt, "clash.txt", "feat\n", "mill: attempt 2"+trailer+"2")
	restackEngGit(t, e.wt, "rm", "-q", "clash.txt")
	restackEngGit(t, e.wt, "commit", "-q", "-m", "mill: attempt 3"+trailer+"3")
	restackEngCommit(t, e.wt, "feat.txt", "feat 5\n", "mill: attempt 5"+trailer+"5")
	e.restackEngSetHead(t)
	onto := e.restackEngMoveMain(t, "clash.txt", "main\n")

	res := e.restackEngMove(t, onto)
	if res.Blocked || res.Conflict != nil {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	head := restackEngGit(t, e.wt, "rev-parse", "HEAD")
	if parent := restackEngGit(t, e.wt, "rev-parse", head+"^"); parent != onto {
		t.Fatalf("parent = %s, want %s", parent, onto)
	}
	if files := restackEngGit(t, e.wt, "diff", "--name-status", onto, head); files != "A\tfeat.txt\nM\tshared.txt" {
		t.Fatalf("net change = %q", files)
	}
	if got := restackEngGit(t, e.wt, "show", head+":feat.txt"); got != "feat 5" {
		t.Fatalf("feat.txt = %q", got)
	}
	if got := restackEngGit(t, e.wt, "show", head+":clash.txt"); got != "main" {
		t.Fatalf("clash.txt = %q", got)
	}
	if br, _ := e.o.Store.GetBranch(context.Background(), restackEngTask); br.HeadSHA != head || br.StartSHA != onto {
		t.Fatalf("branch row = %+v, want head %s start %s", br, head, onto)
	}
}

func TestMoveWithoutPipelineConflictLeavesBranchAtOldHead(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	e.o.Pipeline = nil
	onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)

	res := e.restackEngMove(t, onto)
	e.restackEngAssertBlocked(t, res, "in shared.txt", "rerere did not resolve", strx.Short(onto))
	e.restackEngAssertUnchanged(t)
	if len(e.restackEngEvents(t)) != 0 || e.gates != 0 {
		t.Fatalf("events %v, gates %d; want none", e.restackEngEvents(t), e.gates)
	}
}

func TestMoveReturnConflictLeavesTaskUnblocked(t *testing.T) {
	t.Parallel()
	for name, withPipeline := range map[string]bool{"without pipeline": false, "with failing resolver": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := restackEngSetup(t, runner.Script{runner.RoleResolver: {restackEngResolverStep(nil)}}, true)
			if !withPipeline {
				e.o.Pipeline = nil
			}
			e.o.ReturnConflict = true
			ctx := context.Background()
			before, err := e.o.Store.GetTask(ctx, restackEngTask)
			if err != nil {
				t.Fatal(err)
			}
			onto := e.restackEngMoveMain(t, "shared.txt", restackEngMainSide)

			res := e.restackEngMove(t, onto)
			if res.Blocked || strings.Join(res.Conflict, ",") != "shared.txt" {
				t.Fatalf("result = %+v, want the conflict in shared.txt and not blocked\n%s", res, e.out)
			}
			for _, w := range []string{"shared.txt", strx.Short(onto), restackEngSuffix} {
				if !strings.Contains(res.Reason, w) {
					t.Errorf("reason = %q, want it to contain %q", res.Reason, w)
				}
			}
			after, err := e.o.Store.GetTask(ctx, restackEngTask)
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != store.TaskVerified || after.Status != before.Status || after.Reason != before.Reason || after.RestackBlockedFrom != "" {
				t.Fatalf("task = %s %q (from %q), want it unchanged from %s %q", after.Status, after.Reason, after.RestackBlockedFrom, before.Status, before.Reason)
			}
			e.restackEngAssertUnchanged(t)
		})
	}
}
