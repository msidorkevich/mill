package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// stackConflictData is b/data.txt at the base: ten numbered lines, so that two branches can
// change regions far enough apart to merge cleanly.
const stackConflictData = "1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n"

// stackConflictSetup builds a stack env (stackSetup) whose base also holds b/data.txt, with
// goal g1 of task a (owns a.txt) and task b (owns b/**). policy is the owns_policy.
func stackConflictSetup(t *testing.T, policy string, script runner.Script) *env {
	t.Helper()
	e := stackSetup(t, "true", 1, script,
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	e.p.Cfg.OwnsPolicy = policy
	stackWriteFiles(t, e.root, map[string]string{"b/data.txt": stackConflictData})
	if _, err := gitx.CommitAll(context.Background(), e.root, "data"); err != nil {
		t.Fatal(err)
	}
	return e
}

// stackConflictSibling gives task id a branch of its own, started at main, with one commit
// writing files, and records it in the store. With no files the branch has no commits of
// its own: its head is main.
func stackConflictSibling(t *testing.T, e *env, id string, files map[string]string) store.Branch {
	t.Helper()
	ctx := context.Background()
	base, err := gitx.RevParse(ctx, e.root, "main")
	if err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "sibling")
	name := "mill/" + id
	if err := gitx.AddWorktree(ctx, e.root, wt, name, base); err != nil {
		t.Fatal(err)
	}
	head := base
	if len(files) > 0 {
		stackWriteFiles(t, wt, files)
		if head, err = gitx.CommitAll(ctx, wt, "sibling change"); err != nil {
			t.Fatal(err)
		}
	}
	br := store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, Worktree: wt}
	if err := e.p.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	return br
}

// stackConflictDecisions returns the "stack" value of every owns-outside event of task id
// ("" when the event has none).
func stackConflictDecisions(t *testing.T, e *env, id string) []string {
	t.Helper()
	var out []string
	for _, d := range e.events(t, id, "owns-outside") {
		s, _ := d["stack"].(string)
		out = append(out, s)
	}
	return out
}

// stackConflictDeps returns the dependencies of task id.
func stackConflictDeps(t *testing.T, e *env, id string) []string {
	t.Helper()
	deps, err := e.p.Store.TaskDeps(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return deps
}

// stackConflictAssertNotStacked checks that g1/a was not stacked on g1/b and that its one
// owns-outside event recorded decision.
func stackConflictAssertNotStacked(t *testing.T, e *env, out Outcome, decision string) {
	t.Helper()
	if out.Stacked != "" {
		t.Fatalf("outcome = %+v, want not stacked\n%s", out, e.out)
	}
	if evs := stackEvents(t, e, "g1/a"); len(evs) != 0 {
		t.Fatalf("task-stacked events = %+v", evs)
	}
	if deps := stackConflictDeps(t, e, "g1/a"); slices.Contains(deps, "g1/b") {
		t.Fatalf("g1/a depends on %v; g1/b was added", deps)
	}
	if got := stackConflictDecisions(t, e, "g1/a"); len(got) != 1 || got[0] != decision {
		t.Fatalf("owns-outside stack decisions = %q, want [%s]", got, decision)
	}
}

func TestCleanOwnsOverlapDoesNotStack(t *testing.T) {
	t.Parallel()
	e := stackConflictSetup(t, "warn", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/data.txt": strings.Replace(stackConflictData, "10\n", "ten\n", 1)})},
		runner.RoleVerifier:    {verdict("pass")},
	})
	stackConflictSibling(t, e, "g1/b", map[string]string{"b/data.txt": strings.Replace(stackConflictData, "1\n", "one\n", 1)})
	out := e.run(t, "g1/a")
	stackConflictAssertNotStacked(t, e, out, StackClean)
	// Under warn the sibling's file is not refused: the attempt reaches gate and verifier.
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified under warn\n%s", out, e.out)
	}
	if f, _ := LastFindings(context.Background(), e.p.Store, "g1/a"); len(f) != 0 {
		t.Fatalf("findings recorded: %+v", f)
	}
	if !strings.Contains(e.out.String(), "owned by g1/b, merges cleanly with its branch: not stacking") {
		t.Fatalf("log lacks the decision line:\n%s", e.out)
	}
}

func TestCleanOwnsOverlapUnderEnforceIsRefused(t *testing.T) {
	t.Parallel()
	e := stackConflictSetup(t, "enforce", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/data.txt": strings.Replace(stackConflictData, "10\n", "ten\n", 1)})},
	})
	stackConflictSibling(t, e, "g1/b", map[string]string{"b/data.txt": strings.Replace(stackConflictData, "1\n", "one\n", 1)})
	out := e.run(t, "g1/a")
	stackConflictAssertNotStacked(t, e, out, StackClean)
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v, want blocked after the refused attempt\n%s", out, e.out)
	}
	f, _ := LastFindings(context.Background(), e.p.Store, "g1/a")
	if len(f) != 1 || f[0].File != "b/data.txt" || !strings.Contains(f[0].Issue, "changed a file owned by task g1/b") {
		t.Fatalf("findings = %+v, want the owned-file refusal of b/data.txt", f)
	}
}

func TestConflictingOwnsOverlapStacks(t *testing.T) {
	t.Parallel()
	e := stackConflictSetup(t, "warn", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/data.txt": strings.Replace(stackConflictData, "5\n", "five-a\n", 1)})},
	})
	stackConflictSibling(t, e, "g1/b", map[string]string{"b/data.txt": strings.Replace(stackConflictData, "5\n", "five-b\n", 1)})
	out := e.run(t, "g1/a")
	reason := "stacked on g1/b: waiting for it to be verified"
	if out.Status != store.TaskPending || out.Stacked != "g1/b" || out.Reason != reason {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	stackAssertTask(t, e, "g1/a", reason, "g1/b")
	evs := stackEvents(t, e, "g1/a")
	if len(evs) != 1 || evs[0]["cause"] != "owns" || evs[0]["sibling"] != "g1/b" || stackList(evs[0]["files"]) != "b/data.txt" {
		t.Fatalf("task-stacked events = %+v", evs)
	}
	if got := stackConflictDecisions(t, e, "g1/a"); len(got) != 1 || got[0] != StackConflict {
		t.Fatalf("owns-outside stack decisions = %q, want [conflict]", got)
	}
	// The restore commit leaves the sibling's file as it was at the start.
	br, err := e.p.Store.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(br.Worktree, "b", "data.txt")); err != nil || string(b) != stackConflictData {
		t.Fatalf("b/data.txt = %q, %v; want it restored", b, err)
	}
}

func TestOwnsOverlapWithUnstartedSiblingDoesNotStack(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		branch bool
	}{
		{name: "no branch"},
		{name: "branch without commits", branch: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := stackConflictSetup(t, "warn", runner.Script{
				runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/data.txt": "rewritten\n"})},
				runner.RoleVerifier:    {verdict("pass")},
			})
			if tc.branch {
				stackConflictSibling(t, e, "g1/b", nil)
			}
			out := e.run(t, "g1/a")
			stackConflictAssertNotStacked(t, e, out, StackSiblingNotStarted)
			if out.Status != store.TaskVerified {
				t.Fatalf("outcome = %+v, want verified under warn\n%s", out, e.out)
			}
			if !strings.Contains(e.out.String(), "owned by g1/b, which has no commits of its own yet: not stacking") {
				t.Fatalf("log lacks the decision line:\n%s", e.out)
			}
		})
	}
}

func TestOwnsOverlapCheckFailureIsAnError(t *testing.T) {
	t.Parallel()
	e := stackConflictSetup(t, "warn", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/data.txt": "rewritten\n"})},
	})
	br := stackConflictSibling(t, e, "g1/b", nil)
	br.HeadSHA = strings.Repeat("d", 40) // no such commit: the ancestry check fails
	if err := e.p.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	_, err := e.p.Run(context.Background(), "g1/a")
	if err == nil || !strings.Contains(err.Error(), "sibling g1/b") {
		t.Fatalf("Run error = %v, want the failed check of sibling g1/b\n%s", err, e.out)
	}
	if got := stackConflictDecisions(t, e, "g1/a"); len(got) != 0 {
		t.Fatalf("owns-outside events with decisions %q recorded after a failed check", got)
	}
	if evs := stackEvents(t, e, "g1/a"); len(evs) != 0 {
		t.Fatalf("task-stacked events = %+v", evs)
	}
}
