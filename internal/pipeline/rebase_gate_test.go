package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// rbgSetup runs the task "t", which writes body to file, to verified. resolver scripts the
// resolver runs of the step under test.
func rbgSetup(t *testing.T, file, body string, resolver ...runner.Step) *env {
	t.Helper()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {goalImpl(file, body)},
		runner.RoleVerifier:    {verdict("pass")},
		runner.RoleResolver:    resolver,
	}, nil)
	e.task(t, "t")
	e.runAll(t, "t")
	return e
}

// rbgBaseCommit commits file holding body on the base branch and returns the new tip.
func rbgBaseCommit(t *testing.T, e *env, file, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.root, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	tip, err := gitx.CommitAll(context.Background(), e.root, "base changes "+file)
	if err != nil {
		t.Fatal(err)
	}
	return tip
}

// rbgStep calls the step for task id with its recorded branch.
func rbgStep(t *testing.T, e *env, id string) (store.Branch, bool, *prompt.Finding, error) {
	t.Helper()
	ctx := context.Background()
	task, err := e.p.Store.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return e.p.rebaseBeforeGate(ctx, task, prepFollowBranch(t, e, id))
}

// rbgEvents returns the task-rebased events of task id.
func rbgEvents(t *testing.T, e *env, id string) []store.TaskRebasedData {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.TaskRebasedData
	for _, ev := range evs {
		if ev.Kind != "task-rebased" {
			continue
		}
		var d store.TaskRebasedData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// rbgAtHead requires the worktree of br to be a clean checkout of its branch at br's head.
func rbgAtHead(t *testing.T, br store.Branch) {
	t.Helper()
	ctx := context.Background()
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		t.Fatalf("worktree %s is not on %s", br.Worktree, br.Name)
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil || head != br.HeadSHA {
		t.Fatalf("worktree head = %s, %v; want %s", head, err, br.HeadSHA)
	}
	if dirty, err := gitx.HasChanges(ctx, br.Worktree); err != nil || dirty {
		t.Fatalf("worktree has changes = %v, %v", dirty, err)
	}
}

// rbgUnchanged requires the stored branch, the worktree and the events of task id to be as
// they were when its row was old.
func rbgUnchanged(t *testing.T, e *env, id string, old store.Branch) {
	t.Helper()
	if now := prepFollowBranch(t, e, id); now != old {
		t.Fatalf("stored branch = %+v, want %+v", now, old)
	}
	rbgAtHead(t, old)
	if evs := rbgEvents(t, e, id); len(evs) != 0 {
		t.Fatalf("task-rebased events = %+v, want none", evs)
	}
}

func TestRebaseBeforeGateMovesTaskWithoutDependenciesOntoBaseTip(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "t.txt", "t\n")
	old := prepFollowBranch(t, e, "t")
	tip := rbgBaseCommit(t, e, "base.txt", "base\n")

	br, moved, conflict, err := rbgStep(t, e, "t")
	if err != nil || !moved || conflict != nil {
		t.Fatalf("moved = %v, conflict = %v, err = %v", moved, conflict, err)
	}
	now := prepFollowBranch(t, e, "t")
	if now.StartSHA != tip || now.BaseSHA != tip || now.Base != "main" || now.HeadSHA == old.HeadSHA {
		t.Fatalf("stored branch = %+v, want it on %s with a new head", now, tip)
	}
	if br.StartSHA != now.StartSHA || br.HeadSHA != now.HeadSHA {
		t.Fatalf("returned branch = %+v, stored %+v", br, now)
	}
	rbgAtHead(t, now)
	hasFiles(t, now.Worktree, "t.txt", "base.txt")
	evs := rbgEvents(t, e, "t")
	if want := (store.TaskRebasedData{OldStart: old.StartSHA, NewStart: tip, Onto: "main"}); len(evs) != 1 || evs[0] != want {
		t.Fatalf("task-rebased events = %+v, want one %+v", evs, want)
	}
	if want := "t: moved its own commits from " + old.StartSHA[:10] + " onto main (" + tip[:10] + ")"; strings.Count(e.out.String(), want) != 1 {
		t.Fatalf("log lacks one %q:\n%s", want, e.out)
	}

	// The moved branch holds the tip: a second call does nothing.
	if _, moved, conflict, err := rbgStep(t, e, "t"); err != nil || moved || conflict != nil {
		t.Fatalf("second call: moved = %v, conflict = %v, err = %v", moved, conflict, err)
	}
	if n := len(rbgEvents(t, e, "t")); n != 1 {
		t.Fatalf("task-rebased events after the second call = %d, want 1", n)
	}
}

func TestRebaseBeforeGateLeavesBranchHoldingTheTipAlone(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "t.txt", "t\n")
	old := prepFollowBranch(t, e, "t")
	br, moved, conflict, err := rbgStep(t, e, "t")
	if err != nil || moved || conflict != nil || br != old {
		t.Fatalf("branch = %+v, moved = %v, conflict = %v, err = %v", br, moved, conflict, err)
	}
	rbgUnchanged(t, e, "t", old)
}

func TestRebaseBeforeGateResolvedConflictKeepsBothChanges(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "README", "from task\n", runner.Step{
		Output: json.RawMessage(`{"summary":"kept both lines","resolved":["README"]}`),
		Files:  map[string]string{"README": "from base\nfrom task\n"},
	})
	tip := rbgBaseCommit(t, e, "README", "from base\n")

	_, moved, conflict, err := rbgStep(t, e, "t")
	if err != nil || !moved || conflict != nil {
		t.Fatalf("moved = %v, conflict = %v, err = %v\n%s", moved, conflict, err, e.out)
	}
	now := prepFollowBranch(t, e, "t")
	if now.StartSHA != tip || !prepFollowHas(t, e, tip, now.HeadSHA) {
		t.Fatalf("stored branch = %+v, want it on %s", now, tip)
	}
	rbgAtHead(t, now)
	if got := prepFollowFile(t, e, now.HeadSHA, "README"); got != "from base\nfrom task" {
		t.Fatalf("README = %q, want both changes", got)
	}
	if n := len(rbgEvents(t, e, "t")); n != 1 {
		t.Fatalf("task-rebased events = %d, want 1", n)
	}
}

func TestRebaseBeforeGateUnresolvedConflictReturnsFinding(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "README", "from task\n", runner.Step{
		Output: json.RawMessage(`{"summary":"could not decide","resolved":[]}`),
	})
	old := prepFollowBranch(t, e, "t")
	tip := rbgBaseCommit(t, e, "README", "from base\n")

	br, moved, conflict, err := rbgStep(t, e, "t")
	if err != nil || moved || br != old {
		t.Fatalf("branch = %+v, moved = %v, err = %v", br, moved, err)
	}
	if conflict == nil || conflict.Source != "mill" {
		t.Fatalf("finding = %+v, want one from mill", conflict)
	}
	for _, want := range []string{"main at " + tip[:10], "conflicts in README", "could not decide", "make the task's change compatible with what is on main"} {
		if !strings.Contains(conflict.Issue, want) {
			t.Fatalf("issue %q lacks %q", conflict.Issue, want)
		}
	}
	rbgUnchanged(t, e, "t", old)
}

func TestRebaseBeforeGateStoppedResolverReturnsStop(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "README", "from task\n", runner.Step{RateLimit: &runner.RateLimit{Type: "five_hour"}})
	old := prepFollowBranch(t, e, "t")
	rbgBaseCommit(t, e, "README", "from base\n")

	_, moved, conflict, err := rbgStep(t, e, "t")
	var se *stoppedError
	if !errors.As(err, &se) || !se.rateLimited || moved || conflict != nil {
		t.Fatalf("moved = %v, conflict = %v, err = %v; want a rate-limited stop", moved, conflict, err)
	}
	rbgUnchanged(t, e, "t", old)
}

func TestRebaseBeforeGateFailedMoveReturnsError(t *testing.T) {
	t.Parallel()
	e := rbgSetup(t, "t.txt", "t\n")
	old := prepFollowBranch(t, e, "t")
	rbgBaseCommit(t, e, "base.txt", "base\n")
	// An untracked file in the way of the base's file fails the checkout of the new base.
	if err := os.WriteFile(filepath.Join(old.Worktree, "base.txt"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, moved, conflict, err := rbgStep(t, e, "t")
	if err == nil || moved || conflict != nil {
		t.Fatalf("moved = %v, conflict = %v, err = %v; want an error", moved, conflict, err)
	}
	if now := prepFollowBranch(t, e, "t"); now != old {
		t.Fatalf("stored branch = %+v, want %+v", now, old)
	}
	if n := len(rbgEvents(t, e, "t")); n != 0 {
		t.Fatalf("task-rebased events = %d, want none", n)
	}
}

func TestRebaseBeforeGatePendingDependencyChangesNothing(t *testing.T) {
	t.Parallel()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("b.txt", "b\n")},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.goal(t, nil, []string{"a"})
	e.runAll(t, "g1/a", "g1/b")
	old := prepFollowBranch(t, e, "g1/b")
	newA := prepFollowRedo(t, e, "g1/a", "a.txt", "a redone\n")
	prepFollowPending(t, e, "g1/a")

	br, moved, conflict, err := rbgStep(t, e, "g1/b")
	if err != nil || moved || conflict != nil || br != old {
		t.Fatalf("branch = %+v, moved = %v, conflict = %v, err = %v", br, moved, conflict, err)
	}
	rbgUnchanged(t, e, "g1/b", old)

	// Once the dependency is verified again the same call moves the task onto its new head.
	for _, status := range []string{store.TaskRunning, store.TaskVerified} {
		if err := e.p.Store.SetTaskStatus(context.Background(), "g1/a", status, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, moved, conflict, err := rbgStep(t, e, "g1/b"); err != nil || !moved || conflict != nil {
		t.Fatalf("after the redo: moved = %v, conflict = %v, err = %v", moved, conflict, err)
	}
	if now := prepFollowBranch(t, e, "g1/b"); now.StartSHA != newA || now.Base != "mill/g1/a" {
		t.Fatalf("stored branch = %+v, want it on %s", now, newA)
	}
}
