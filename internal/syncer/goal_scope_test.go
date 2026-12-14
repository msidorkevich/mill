package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// gsTwoGoals is two goals g1 and g2, each with task a and task b depending on it (b approved,
// queued behind its unpublished parent), both verified, and each goal's a merged directly into
// the remote main. A third goal g3 has its only task landed but is not marked landed yet.
func gsTwoGoals(t *testing.T) Options {
	t.Helper()
	o, bare := fixture(t)
	ctx := context.Background()
	root := o.Paths.Root
	base := git(t, root, "rev-parse", "HEAD")
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", bare, forge)
	git(t, forge, "checkout", "-q", "-B", "main", "origin/main")
	for _, name := range []string{"one", "two"} {
		pl := plan.Plan{Goal: name, Tasks: []taskspec.Spec{
			{ID: "a", Title: "Task a", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
			{ID: "b", Title: "Task b", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}},
		}}
		raw, _ := json.Marshal(pl)
		g, err := o.Store.CreateGoal(ctx, name, raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
			t.Fatal(err)
		}
		aWT, bWT := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
		git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/a", aWT, base)
		aHead := writeCommit(t, aWT, g.ID+"-a.txt", "work on "+g.ID+"/a")
		git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/b", bWT, aHead)
		bHead := writeCommit(t, bWT, g.ID+"-b.txt", "work on "+g.ID+"/b")
		for _, br := range []store.Branch{
			{TaskID: g.ID + "/a", Name: "mill/" + g.ID + "/a", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: aHead, GateSHA: aHead, Worktree: aWT},
			{TaskID: g.ID + "/b", Name: "mill/" + g.ID + "/b", Base: "mill/" + g.ID + "/a", BaseSHA: aHead, StartSHA: aHead, HeadSHA: bHead, GateSHA: bHead, Worktree: bWT},
		} {
			if err := o.Store.SaveBranch(ctx, br); err != nil {
				t.Fatal(err)
			}
			storetest.SetStatus(t, o.Store, br.TaskID, store.TaskVerified)
		}
		if _, err := o.Store.AppendEvent(ctx, "task-verdict", g.ID, g.ID+"/b", map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
			t.Fatal(err)
		}
		if err := o.Store.ApproveTask(ctx, g.ID+"/b", 0); err != nil {
			t.Fatal(err)
		}
		git(t, root, "push", "-q", bare, "mill/"+g.ID+"/a:refs/heads/"+g.ID+"-a")
		git(t, forge, "fetch", "-q", "origin")
		git(t, forge, "merge", "-q", "--no-ff", "-m", "Merge "+g.ID+"/a", "origin/"+g.ID+"-a")
	}
	git(t, forge, "push", "-q", "origin", "main")

	pl := plan.Plan{Goal: "three", Tasks: []taskspec.Spec{
		{ID: "c", Title: "Task c", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
	}}
	raw, _ := json.Marshal(pl)
	g, err := o.Store.CreateGoal(ctx, "three", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, g.ID+"/c", store.TaskLanded)

	o.Cfg.CheckCmd = "true"
	o.Cfg.Publish = "manual"
	o.Cfg.CleanOnLand = "local"
	o.SkipCIStatus = true
	o.DrainQueue = true
	o.Out = &bytes.Buffer{}
	return o
}

func TestSyncGoalScopeLandsRestacksDrainsAndCleansOnlyThatGoal(t *testing.T) {
	t.Parallel()
	o := gsTwoGoals(t)
	ctx := context.Background()
	g2b, err := o.Store.GetBranch(ctx, "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	o.Goal = "g1"

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 1 || res.Landed[0].TaskID != "g1/a" {
		t.Fatalf("landed = %+v", res.Landed)
	}
	if len(res.Restacked) != 1 || res.Restacked[0].TaskID != "g1/b" {
		t.Fatalf("restacked = %+v", res.Restacked)
	}
	if len(res.Queue.Published) != 1 || res.Queue.Published[0].TaskID != "g1/b" || len(res.Queue.Waiting) != 0 {
		t.Fatalf("queue = %+v\n%s", res.Queue, o.Out)
	}
	if len(res.Cleaned) != 1 || res.Cleaned[0].TaskID != "g1/a" {
		t.Fatalf("cleaned = %+v, not cleaned = %+v", res.Cleaned, res.NotCleaned)
	}
	if len(res.GoalsLanded) != 0 {
		t.Fatalf("goals landed = %+v", res.GoalsLanded)
	}

	for id, want := range map[string]string{"g1/a": store.TaskLanded, "g1/b": store.TaskPublished, "g2/a": store.TaskVerified, "g2/b": store.TaskVerified} {
		if tk, err := o.Store.GetTask(ctx, id); err != nil || tk.Status != want {
			t.Errorf("%s status = %s (%v), want %s", id, tk.Status, err, want)
		}
	}
	if after, err := o.Store.GetBranch(ctx, "g2/b"); err != nil || after.HeadSHA != g2b.HeadSHA || after.BaseSHA != g2b.BaseSHA || after.Base != g2b.Base {
		t.Errorf("g2/b branch = %+v (%v), want unchanged %+v", after, err, g2b)
	}
	if tk, _ := o.Store.GetTask(ctx, "g2/b"); !tk.Approved {
		t.Errorf("g2/b left the approval queue")
	}
	if gitx.BranchExists(ctx, o.Paths.Root, "mill/g1/a") {
		t.Errorf("mill/g1/a was not cleaned up")
	}
	if !gitx.BranchExists(ctx, o.Paths.Root, "mill/g2/a") {
		t.Errorf("mill/g2/a was cleaned up")
	}
	if g, err := o.Store.GetGoal(ctx, "g3"); err != nil || g.Status == store.GoalLanded {
		t.Errorf("goal g3 = %s (%v), want it left for its own sync", g.Status, err)
	}

	// Without a goal the same sync covers the rest.
	o.Goal = ""
	res, err = Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 1 || res.Landed[0].TaskID != "g2/a" {
		t.Fatalf("unscoped landed = %+v", res.Landed)
	}
	if len(res.GoalsLanded) != 1 || res.GoalsLanded[0] != "g3" {
		t.Fatalf("unscoped goals landed = %+v", res.GoalsLanded)
	}
}

// gsConflicting is revertingGoal (g1/b's restack onto g1/a's new head conflicts) with a
// pipeline on the fake runner playing script.
func gsConflicting(t *testing.T, script runner.Script) (Options, *runner.Fake) {
	t.Helper()
	o, _ := revertingGoal(t, false)
	o.Cfg.WorktreeRoot = t.TempDir()
	o.Cfg.Runner.Kind = "fake"
	o.Cfg.Runner.FakeScript = "unused"
	o.Cfg.Budget.Task = budget.Limits{}
	o.Cfg.Budget.Goal = budget.Limits{}
	o.SkipCIStatus = true
	o.Cfg.CleanOnLand = "off"
	fake := runner.NewFake(script)
	out := &bytes.Buffer{}
	o.Out = out
	o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: o.Store, Runner: fake, Host: host.NewExec(), Cfg: o.Cfg, Paths: o.Paths, Home: t.TempDir(), Out: out}
	return o, fake
}

func TestSyncWithoutFreeAgentSlotLeavesConflictingTaskForNextCheck(t *testing.T) {
	t.Parallel()
	o, fake := gsConflicting(t, runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}})
	asked := 0
	o.TryAgent = func(string) (func(), bool) {
		asked++
		return nil, false
	}
	ctx := context.Background()
	before, _ := o.Store.GetBranch(ctx, "g1/b")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if asked != 1 {
		t.Fatalf("TryAgent asked %d times, want 1", asked)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].TaskID != "g1/b" || !strings.Contains(res.Skipped[0].Reason, "no agent slot is free (max_parallel)") ||
		!strings.Contains(res.Skipped[0].Reason, "next check") {
		t.Fatalf("skipped = %+v", res.Skipped)
	}
	if len(res.Blocked) != 0 || len(res.Restacked) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if calls := fake.Calls(); len(calls) != 0 {
		t.Fatalf("runner calls = %+v, want none", calls)
	}
	tk, _ := o.Store.GetTask(ctx, "g1/b")
	if tk.Status != store.TaskVerified || tk.Reason != "" {
		t.Fatalf("task = %s (%q), want verified", tk.Status, tk.Reason)
	}
	after, _ := o.Store.GetBranch(ctx, "g1/b")
	if after.HeadSHA != before.HeadSHA || after.BaseSHA != before.BaseSHA || after.StartSHA != before.StartSHA {
		t.Errorf("branch row changed: %+v -> %+v", before, after)
	}
	if head := git(t, after.Worktree, "rev-parse", "HEAD"); head != before.HeadSHA {
		t.Errorf("git head = %s, want unchanged %s", head, before.HeadSHA)
	}
	if st := git(t, after.Worktree, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %q", st)
	}
	attempts, err := o.Store.Attempts(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range attempts {
		if a.Origin == store.OriginResolve {
			t.Errorf("resolver attempt recorded: %+v", a)
		}
	}
}

func TestSyncTryAgentReleasesSlotOnceAfterResolverEnds(t *testing.T) {
	t.Parallel()
	o, fake := gsConflicting(t, runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}})
	released, callsAtRelease := 0, -1
	o.TryAgent = func(string) (func(), bool) {
		return func() {
			released++
			callsAtRelease = len(fake.Calls())
		}, true
	}
	ctx := context.Background()

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if released != 1 {
		t.Fatalf("released %d times, want 1", released)
	}
	if callsAtRelease != 1 || len(fake.Calls()) != 1 || fake.Calls()[0].Role != runner.RoleResolver {
		t.Fatalf("runner calls at release = %d, after = %+v", callsAtRelease, fake.Calls())
	}
	if len(res.Blocked) != 1 || res.Blocked[0].TaskID != "g1/b" || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v", res)
	}
	if tk, _ := o.Store.GetTask(ctx, "g1/b"); tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "agent crashed") {
		t.Fatalf("task = %s (%q), want blocked by the resolver failure", tk.Status, tk.Reason)
	}
}
