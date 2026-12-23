package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// scopeOwnSetup builds goal g1 (task a owns a.txt) under the enforce policy with one
// attempt, the fake implementer writing a.txt and the given extra files.
func scopeOwnSetup(t *testing.T, extra map[string]string, scope ...string) *env {
	t.Helper()
	files := map[string]string{"a.txt": "a\n"}
	for k, v := range extra {
		files[k] = v
	}
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {impl(files)},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.OwnsPolicy = "enforce"; c.MaxAttempts = 1 })
	e.ownsGoal(t)
	if len(scope) > 0 {
		if err := e.p.Store.AddTaskScopeFiles(context.Background(), "g1/a", "test", scope); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func TestOwnsScopeFilesChangeIsNotRefused(t *testing.T) {
	t.Parallel()
	e := scopeOwnSetup(t, map[string]string{"extra.txt": "x\n"}, "extra.txt")
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if ow := e.ownsOwners(t, "g1/a"); len(ow) != 0 {
		t.Fatalf("owns-outside events = %+v", ow)
	}
}

func TestOwnsScopeFilesAreListedForVerifier(t *testing.T) {
	t.Parallel()
	e := scopeOwnSetup(t, map[string]string{"extra.txt": "x\n"}, "extra.txt")
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ps := prompts(e.fake, runner.RoleVerifier)
	if len(ps) != 1 || !strings.Contains(ps[0], "## Files the task may change besides the files it owns\n- extra.txt\n") ||
		strings.Contains(ps[0], "## Files changed outside the files the task owns") {
		t.Fatalf("verifier prompt:\n%v", ps)
	}
}

func TestOwnsScopeFilesDoNotAllowOtherFiles(t *testing.T) {
	t.Parallel()
	e := scopeOwnSetup(t, map[string]string{"extra.txt": "x\n", "stray.txt": "x\n"}, "extra.txt")
	if out := e.run(t, "g1/a"); out.Status == store.TaskVerified {
		t.Fatalf("outcome = %+v, want a refused attempt\n%s", out, e.out)
	}
	evs := ownsReqEvents(t, e, "g1/a")
	if len(evs) != 1 || strings.Join(evs[0].Files, ",") != "stray.txt" {
		t.Fatalf("owns-outside events = %+v\n%s", evs, e.out)
	}
}

// scopeOwnLoopRun runs g1/a, whose two attempts fail the gate the same way while a
// merge-check request names loopDepFile, recorded also as a scope file of a, in a goal where
// the verified sibling b owns loopDepFile. It returns the task-loop event.
func scopeOwnLoopRun(t *testing.T) map[string]any {
	t.Helper()
	ctx := context.Background()
	pass := filepath.Join(t.TempDir(), "pass")
	e := setup(t, stackGate(pass, "internal/y", "TestZ"), runner.Script{runner.RoleImplementer: loopImpls(5)},
		func(c *config.Config) { c.OwnsPolicy = "warn"; c.MaxAttempts = 5 })
	stackWriteFiles(t, e.root, loopBase)
	if _, err := gitx.CommitAll(ctx, e.root, "go module"); err != nil {
		t.Fatal(err)
	}
	e.ownsDepsGoal(t, goalTask{id: "a", owns: []string{"a.txt"}}, goalTask{id: "b", owns: []string{loopDepFile}})
	storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskVerified)
	if err := e.p.Store.AddTaskScopeFiles(ctx, "g1/a", "merge-check", []string{loopDepFile}); err != nil {
		t.Fatal(err)
	}
	req := prompt.Finding{Source: "merge-check", File: loopDepFile, Issue: "resolve the conflict in " + loopDepFile}
	if _, err := e.p.Store.AppendEvent(ctx, "attempt-findings", "", "g1/a", map[string]any{"attempt": 0, "findings": []prompt.Finding{req}}); err != nil {
		t.Fatal(err)
	}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	loops := loopEvents(t, e, "g1/a", LoopEvent)
	if len(loops) != 1 {
		t.Fatalf("task-loop events = %+v", loops)
	}
	return loops[0]
}

func TestOwnsScopeFilesRequestedDoNotStackOnSiblingOwner(t *testing.T) {
	t.Parallel()
	ev := scopeOwnLoopRun(t)
	if ev["dependency"] != "" {
		t.Fatalf("dependency = %v, want empty for a requested scope file; event %+v", ev["dependency"], ev)
	}
	if got := loopDepOwners(t, ev); len(got) != 0 {
		t.Fatalf("owners of %s = %v, want none", loopDepFile, got)
	}
}
