package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// smePlan stacks the children c1 and c2 on p, and d on c1.
const smePlan = `{
  "goal": "Stacked merge",
  "assumptions": [],
  "tasks": [
    {"id": "p", "title": "P", "kind": "implement", "spec": "write p.txt", "acceptance": ["p.txt exists"],
     "checks": ["test -f p.txt"], "owns": ["p.txt"], "depends_on": [], "size": "S"},
    {"id": "c1", "title": "C1", "kind": "implement", "spec": "write c1.txt", "acceptance": ["c1.txt exists"],
     "checks": ["test -f c1.txt"], "owns": ["c1.txt"], "depends_on": ["p"], "size": "S"},
    {"id": "c2", "title": "C2", "kind": "implement", "spec": "write c2.txt", "acceptance": ["c2.txt exists"],
     "checks": ["test -f c2.txt"], "owns": ["c2.txt"], "depends_on": ["p"], "size": "S"},
    {"id": "d", "title": "D", "kind": "implement", "spec": "write d.txt", "acceptance": ["d.txt exists"],
     "checks": ["test -f d.txt"], "owns": ["d.txt"], "depends_on": ["c1"], "size": "S"}
  ]
}`

// smeScript is the fake runner's script for smePlan; d's verifier answers with dVerdict.
func smeScript(dVerdict string) string {
	findings := `[]`
	if dVerdict == "fail" {
		findings = `[{"file": "d.txt", "line": 1, "issue": "wrong content"}]`
	}
	return `{"tasks": {
  "g2/p": ` + taskSteps(`{"p.txt": "p\n"}`) + `,
  "g2/c1": ` + taskSteps(`{"c1.txt": "c1\n"}`) + `,
  "g2/c2": ` + taskSteps(`{"c2.txt": "c2\n"}`) + `,
  "g2/d": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"d.txt": "d\n"}}],
           "verifier": [{"output": {"verdict": "` + dVerdict + `", "summary": "` + dVerdict + `", "findings": ` + findings + `}}]}
}}`
}

// smeRun runs mill with millisecond poll intervals and fails the test unless it exits 0.
func smeRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	r := runEnv(t, root, Env{SchedulerPoll: time.Millisecond, TaskRunPoll: time.Millisecond}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// smeMerge merges the remote branch src into the remote branch dst with a merge commit in the
// forge clone dir, as the review host does when a review is merged.
func smeMerge(t *testing.T, dir, src, dst string) {
	t.Helper()
	gitC(t, dir, "fetch", "-q", "--prune", "origin")
	gitC(t, dir, "checkout", "-q", "-B", dst, "origin/"+dst)
	gitC(t, dir, "merge", "-q", "--no-ff", "-m", "Merge "+src, "origin/"+src)
	gitC(t, dir, "push", "-q", "origin", dst)
}

func smeTask(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func smeBranch(t *testing.T, s *store.Store, id string) store.Branch {
	t.Helper()
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestStackedMergeRecoversThroughSyncRebaseAndPublish(t *testing.T) {
	shortApproveGateSlotPoll(t)
	ctx := context.Background()
	// d fails verification on the first run, which leaves it blocked with a commit.
	root := goalRepo(t, smeScript("fail"), "")
	smeRun(t, root, "plan", "--file", writePlan(t, smePlan))
	smeRun(t, root, "plan", "approve", "g2")
	r := runEnv(t, root, Env{SchedulerPoll: time.Millisecond, TaskRunPoll: time.Millisecond}, "run", "g2")
	s := openTestStore(t, root)
	for id, want := range map[string]string{"g2/p": store.TaskVerified, "g2/c1": store.TaskVerified,
		"g2/c2": store.TaskVerified, "g2/d": store.TaskBlocked} {
		if got := smeTask(t, s, id).Status; got != want {
			t.Fatalf("%s = %s, want %s: %+v", id, got, want, r)
		}
	}
	bare := addRemote(t, root)

	// 1. Publish p, then the children stacked on it.
	for _, id := range []string{"g2/p", "g2/c1", "g2/c2"} {
		smeRun(t, root, "review", "approve", id)
	}

	// 2. p merges into main; then the children merge into review/g2/p and lose their branches.
	f := forge(t, bare)
	smeMerge(t, f, "review/g2/p", "main")
	children := []string{"g2/c1", "g2/c2"}
	before := map[string]store.Branch{}
	for _, id := range children {
		smeMerge(t, f, "review/"+id, "review/g2/p")
		gitC(t, f, "push", "-q", "origin", ":review/"+id)
		before[id] = smeBranch(t, s, id)
	}

	// 3. Sync blocks the children and pushes nothing. The hook records every push from here.
	pushLog := filepath.Join(t.TempDir(), "pushes.log")
	hook := filepath.Join(bare, "hooks", "pre-receive")
	testenv.WriteExecutable(t, hook, []byte("#!/bin/sh\ncat >> '"+pushLog+"'\n"))
	refs := remoteRefs(t, bare)
	r = smeRun(t, root, "sync")
	if got := smeTask(t, s, "g2/p").Status; got != store.TaskLanded {
		t.Fatalf("g2/p = %s, want landed: %+v", got, r)
	}
	for _, id := range children {
		want := "the review of " + id + " was merged into review/g2/p, which had already landed, so its changes are not in main; " +
			"open a pull request from review/g2/p into main, merge it, then run `mill sync`"
		if tk := smeTask(t, s, id); tk.Status != store.TaskBlocked || tk.Reason != want {
			t.Errorf("%s = %s (%q), want blocked (%q)", id, tk.Status, tk.Reason, want)
		}
		if !strings.Contains(r.stdout, want) {
			t.Errorf("sync output lacks the reason of %s:\n%s", id, r.stdout)
		}
		if got := smeBranch(t, s, id); got != before[id] {
			t.Errorf("%s branch changed:\n%+v\nwant\n%+v", id, got, before[id])
		}
	}
	if b, err := os.ReadFile(pushLog); !os.IsNotExist(err) {
		t.Errorf("sync pushed to the remote: %q (err %v)", b, err)
	}
	after := remoteRefs(t, bare)
	for _, id := range children {
		if sha, ok := after["refs/heads/review/"+id]; ok {
			t.Errorf("review/%s is on the remote again at %s", id, sha)
		}
	}
	if after["refs/heads/main"] != refs["refs/heads/main"] || after["refs/heads/review/g2/p"] != refs["refs/heads/review/g2/p"] {
		t.Errorf("remote refs changed: %v, want %v", after, refs)
	}
	if t.Failed() {
		t.FailNow()
	}

	// 4. A person merges review/g2/p into main.
	smeMerge(t, f, "review/g2/p", "main")
	tip := gitC(t, f, "rev-parse", "HEAD")

	// 5. Sync lands the children.
	r = smeRun(t, root, "sync")
	for _, id := range children {
		if tk := smeTask(t, s, id); tk.Status != store.TaskLanded {
			t.Fatalf("%s = %s (%q), want landed: %+v", id, tk.Status, tk.Reason, r)
		}
		if !strings.Contains(r.stdout, id+": landed in ") {
			t.Errorf("sync output lacks the landed line of %s:\n%s", id, r.stdout)
		}
	}

	// 6. With c1's local branch gone, d is rebased onto the base, verified and published.
	c1 := smeBranch(t, s, "g2/c1")
	if gitx.BranchExists(ctx, root, c1.Name) {
		gitC(t, root, "worktree", "remove", "--force", c1.Worktree)
		gitC(t, root, "branch", "-D", c1.Name)
	}
	r = smeRun(t, root, "task", "rebase", "g2/d")
	if !strings.Contains(r.stdout, "Rebased g2/d onto main") {
		t.Errorf("rebase output:\n%s", r.stdout)
	}
	d := smeBranch(t, s, "g2/d")
	if d.Base != "main" || d.BaseSHA != tip || d.StartSHA != tip {
		t.Errorf("g2/d row = %+v, want base main at %s", d, tip)
	}
	if files := gitC(t, root, "diff", "--name-only", tip, d.Name); files != "d.txt" {
		t.Errorf("g2/d own changes = %q, want d.txt", files)
	}

	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(smeScript("pass")), 0o644); err != nil {
		t.Fatal(err)
	}
	r = smeRun(t, root, "run", "g2", "--retry-blocked")
	if tk := smeTask(t, s, "g2/d"); tk.Status != store.TaskVerified {
		t.Fatalf("g2/d = %s (%q), want verified: %+v", tk.Status, tk.Reason, r)
	}
	smeRun(t, root, "review", "approve", "g2/d")
	if got := smeTask(t, s, "g2/d").Status; got != store.TaskPublished {
		t.Errorf("g2/d = %s, want published", got)
	}
	pub := remoteRefs(t, bare)["refs/heads/review/g2/d"]
	if pub == "" || pub != smeBranch(t, s, "g2/d").PublishedSHA {
		t.Fatalf("review/g2/d = %q, recorded %q", pub, smeBranch(t, s, "g2/d").PublishedSHA)
	}
	if got := gitC(t, bare, "rev-list", "--parents", "-n1", pub); got != pub+" "+tip {
		t.Errorf("published parents = %q, want %s on %s", got, pub, tip)
	}
	if files := gitC(t, bare, "diff", "--name-only", tip, pub); files != "d.txt" {
		t.Errorf("published changes = %q, want d.txt", files)
	}
}
