package keeper

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// fixApproveSetup is setup with g1/a approved, main moved so that the task's restack conflicts
// (rerere resolves it) and the gate checkCmd re-run after the restack.
func fixApproveSetup(t *testing.T, checkCmd string, script runner.Script) *env {
	t.Helper()
	e := setup(t, checkCmd, script)
	if err := e.o.Store.ApproveTask(context.Background(), taskID, 1); err != nil {
		t.Fatal(err)
	}
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	return e
}

// fixApproveTask loads g1/a.
func fixApproveTask(t *testing.T, e *env) store.Task {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestFixerThatChangedNothingKeepsApprovalAndTaskIsPublishedFromQueue(t *testing.T) {
	t.Parallel()
	// The gate fails once (after the restack) and passes on the fixer's re-run.
	marker := filepath.Join(t.TempDir(), "gate-ran")
	gate := fmt.Sprintf("if [ -f %q ]; then exit 0; fi; touch %q; exit 1", marker, marker)
	e := fixApproveSetup(t, gate, runner.Script{
		runner.RoleImplementer: {implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	e.o.Cfg.GateRerun = false // the restack gate fails once and is not re-run

	res := e.pass(t)
	if len(res.Fixed) != 1 || res.Fixed[0] != taskID || len(res.Blocked) != 0 || len(res.NeedsApproval) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if len(res.Queue.Published) != 1 || res.Queue.Published[0].TaskID != taskID {
		t.Fatalf("queue = %+v, want %s published in the same pass\n%s", res.Queue, taskID, e.out)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+taskID); got != res.Queue.Published[0].SHA {
		t.Errorf("remote review branch at %s, queue says %s", got, res.Queue.Published[0].SHA)
	}
	tk := fixApproveTask(t, e)
	if tk.Status != store.TaskPublished || !tk.Approved {
		t.Errorf("task = %s approved=%v, want published and still approved", tk.Status, tk.Approved)
	}
	if strings.Contains(e.out.String(), "approve it again") {
		t.Errorf("log asks to approve again although nothing changed:\n%s", e.out)
	}
	if !strings.Contains(e.out.String(), taskID+": the fixer changed no file; the approval stands") {
		t.Errorf("log does not say the approval stands:\n%s", e.out)
	}
}

func TestFixerThatChangedFilesNeedsApprovalAgain(t *testing.T) {
	t.Parallel()
	e := fixApproveSetup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})

	res := e.pass(t)
	if len(res.Fixed) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if len(res.NeedsApproval) != 1 || res.NeedsApproval[0] != taskID {
		t.Fatalf("needs approval = %v, want [%s]\n%s", res.NeedsApproval, taskID, e.out)
	}
	if len(res.Queue.Published) != 0 {
		t.Errorf("queue published %+v; a changed task needs a new approval first", res.Queue.Published)
	}
	tk := fixApproveTask(t, e)
	if tk.Status != store.TaskVerified || tk.Approved {
		t.Errorf("task = %s approved=%v, want verified without approval", tk.Status, tk.Approved)
	}
	want := taskID + ": the fixer changed 1 file(s); approve it again with `mill review approve " + taskID + "`"
	if !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
}

func TestFlakyGateOfTheFixerKeepsTheApprovalAndProposesAFix(t *testing.T) {
	t.Parallel()
	// The gate fails after the restack, then once more in the fixer's gate, whose re-run passes.
	dir := t.TempDir()
	first, second := filepath.Join(dir, "first"), filepath.Join(dir, "second")
	gate := fmt.Sprintf("[ -f %q ] || { touch %q; exit 1; }; [ -f %q ] || { touch %q; exit 1; }", first, first, second, second)
	e := fixApproveSetup(t, gate, runner.Script{
		runner.RoleImplementer: {implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	e.o.Cfg.GateRerun = false                    // the restack gate fails once and is not re-run
	e.o.Pipeline.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	e.o.Cfg.AutoApproveFlakyFix = false

	res := e.pass(t)
	if len(res.Fixed) != 1 || len(res.Blocked) != 0 || len(res.NeedsApproval) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if tk := fixApproveTask(t, e); tk.Status != store.TaskPublished || !tk.Approved {
		t.Errorf("task = %s approved=%v, want published and still approved", tk.Status, tk.Approved)
	}
	goals, err := e.o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var drafts []string
	for _, g := range goals {
		if g.Status == store.GoalDraft {
			drafts = append(drafts, g.Title)
		}
	}
	if len(drafts) != 1 || !strings.Contains(drafts[0], "Fix the flaky command") {
		t.Errorf("draft goals = %v, want one that fixes the flaky gate\n%s", drafts, e.out)
	}
}
