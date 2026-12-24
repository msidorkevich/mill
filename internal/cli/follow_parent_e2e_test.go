//go:build e2e

package cli

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// followE2EScript is the fake script of goal g1: a writes a.txt in its first attempt and
// rewrites it in its second (the redo); b and c have one implementer turn each, so a second turn
// of either would find no step in the script and fail. Their second verifier step serves the
// verifier that checks a followed head.
func followE2EScript() string {
	a := `{"implementer": [
    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "old\n"}},
    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "new\n"}}],
   "verifier": [
    {"output": {"verdict": "pass", "summary": "ok", "findings": []}},
    {"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	return `{"tasks": {"g1/a": ` + a + `,
  "g1/b": ` + followE2ESteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + followE2ESteps(`{"c.txt": "c\n"}`) + `}}`
}

// followE2ESteps is one implementer turn writing files and two passing verifier turns.
func followE2ESteps(files string) string {
	pass := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	return `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": ` + files + `}],
   "verifier": [` + pass + `, ` + pass + `]}`
}

// followE2EImplementers is the number of implementer attempts recorded for task id.
func followE2EImplementers(t *testing.T, s *store.Store, id string) (n int) {
	t.Helper()
	as, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Role == "implementer" {
			n++
		}
	}
	return n
}

// followE2EBranch is the branch name and head of task id.
func followE2EBranch(t *testing.T, s *store.Store, id string) (name, head string) {
	t.Helper()
	b, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b.Name, b.HeadSHA
}

// followE2EHas reports whether commit is in the history of branch.
func followE2EHas(t *testing.T, root, commit, branch string) bool {
	t.Helper()
	ok, err := gitx.IsAncestor(context.Background(), root, commit, branch)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// followE2EShow is the content of path at branch.
func followE2EShow(t *testing.T, root, branch, path string) string {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "show", branch+":"+path).Output()
	if err != nil {
		t.Fatalf("git show %s:%s: %v", branch, path, err)
	}
	return string(out)
}

func TestStackFollowsRedoneParent(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g := newGates(t)
	root := schedRepo(t, followE2EScript(), 3)
	approvePlan(t, root, "g1", schedPlan(t, g, "Follow",
		schedTask{id: "a", file: "a.txt"},
		schedTask{id: "b", file: "b.txt", deps: []string{"a"}},
		schedTask{id: "c", file: "c.txt", barrier: "g1-c", deps: []string{"b"}}))
	s := openTestStore(t, root)
	r := startRun(t, root, g)

	// a and b are verified and c's attempt is held in its gate.
	waitHeld(t, s, r, "g1/c")
	waitStatus(t, s, r, "g1/a", store.TaskVerified)
	waitStatus(t, s, r, "g1/b", store.TaskVerified)
	_, oldHead := followE2EBranch(t, s, "g1/a")
	bBranch, bOld := followE2EBranch(t, s, "g1/b")
	cBranch, cOld := followE2EBranch(t, s, "g1/c")
	if !followE2EHas(t, root, oldHead, bBranch) || !followE2EHas(t, root, oldHead, cBranch) {
		t.Fatalf("b and c do not start from a's first head %s", oldHead)
	}

	// a is sent back and verified again at a new head while c's attempt keeps running.
	if rv := run(t, root, nil, "review", "changes", "g1/a", "-m", "redo it"); rv.code != ExitOK {
		t.Fatalf("review changes g1/a: %+v", rv)
	}
	waitSched(t, r, "g1/a to be verified at a new head", func() bool {
		st, _ := statusOf(t, s, "g1/a")
		_, head := followE2EBranch(t, s, "g1/a")
		return st == store.TaskVerified && head != oldHead && followE2EImplementers(t, s, "g1/a") == 2
	})
	_, newHead := followE2EBranch(t, s, "g1/a")

	// b is moved onto it while c still runs.
	waitSched(t, r, "g1/b to be followed onto a's new head", func() bool {
		st, _ := statusOf(t, s, "g1/b")
		return st == store.TaskVerified && followE2EHas(t, root, newHead, bBranch)
	})
	if st, ph := statusOf(t, s, "g1/c"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g1/c = %s (%s) while b followed a, want still running its gate", st, ph)
	}

	// c ends its attempt and is moved onto b's new head.
	g.release(t, "g1-c")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("run: code %d\nstdout: %s\nstderr: %s", code, r.stdout, r.stderr)
	}
	out := r.stdout.String()

	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		if st, _ := statusOf(t, s, id); st != store.TaskVerified {
			t.Errorf("%s = %s, want verified\n%s", id, st, out)
		}
	}
	_, bHead := followE2EBranch(t, s, "g1/b")
	for _, br := range []string{bBranch, cBranch} {
		if !followE2EHas(t, root, newHead, br) {
			t.Errorf("%s does not contain a's new head %s", br, newHead)
		}
		// The changed file of a's redo is there once, as the redo wrote it.
		if got := followE2EShow(t, root, br, "a.txt"); got != "new\n" {
			t.Errorf("a.txt on %s = %q, want the redo's %q", br, got, "new\n")
		}
	}
	// a's redo is built on its first commit, so a's old commits are those the stack made on a's
	// old head: b's and c's first commits, which the follow replaced.
	for br, old := range map[string]string{bBranch: bOld, cBranch: cOld} {
		if followE2EHas(t, root, old, br) {
			t.Errorf("%s still holds its commit %s made on a's old head %s", br, old, oldHead)
		}
	}
	if !followE2EHas(t, root, bHead, cBranch) {
		t.Errorf("%s does not contain b's new head %s", cBranch, bHead)
	}
	if n := followE2ECommitsAbove(t, root, newHead, bBranch); n != 1 {
		t.Errorf("%s has %d commits above a's new head, want 1 (b's own change)", bBranch, n)
	}
	if n := followE2ECommitsAbove(t, root, newHead, cBranch); n != 2 {
		t.Errorf("%s has %d commits above a's new head, want 2 (b's and c's own change)", cBranch, n)
	}

	// No implementer turn for b after a was redone; c ran its one attempt and was not stopped.
	if n := followE2EImplementers(t, s, "g1/b"); n != 1 {
		t.Errorf("g1/b has %d implementer attempts, want 1", n)
	}
	if n := followE2EImplementers(t, s, "g1/c"); n != 1 {
		t.Errorf("g1/c has %d implementer attempts, want 1", n)
	}
	if strings.Contains(out, "interrupted") {
		t.Errorf("the run interrupted a task:\n%s", out)
	}
	evs, err := s.TaskEvents(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == "task-requeued" {
			t.Errorf("g1/c was requeued: %s", ev.Data)
		}
	}
}

// followE2ECommitsAbove is the number of commits of branch that are not in base.
func followE2ECommitsAbove(t *testing.T, root, base, branch string) int {
	t.Helper()
	out, err := exec.Command("git", "-C", root, "rev-list", "--count", base+".."+branch).Output()
	if err != nil {
		t.Fatalf("git rev-list: %v", err)
	}
	var n int
	if _, err := fmt.Sscan(strings.TrimSpace(string(out)), &n); err != nil {
		t.Fatal(err)
	}
	return n
}
