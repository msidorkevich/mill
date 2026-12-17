package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	sarResolve = `"output": {"summary": "kept both sides", "resolved": ["a.txt"]}, "files": {"a.txt": "resolved\n"}`
	sarGiveUp  = `{"error": "cannot reconcile a.txt"}`
)

// sarConflict makes a repo whose goal g1 is verified (a and b, and c depending on both), with a
// remote whose main conflicts with g1/a in a.txt. resolver is the fake step of g1/a's
// resolver; its verifier passes the result.
func sarConflict(t *testing.T, resolver string) (root, bare string) {
	t.Helper()
	root, bare = publishedGoal(t)
	script := `{"tasks": {"g1/a": {"resolver": [` + resolver + `],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	f := forge(t, bare)
	forgeCommit(t, f, "a.txt", "forge\n", "conflicting a.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	return root, bare
}

// sarConfig replaces old by new in root's config.
func sarConfig(t *testing.T, root, old, new string) {
	t.Helper()
	path := project.PathsAt(root).Config
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), old) {
		t.Fatalf("config lacks %q:\n%s", old, data)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// sarNoRunner makes building root's runner fail.
func sarNoRunner(t *testing.T, root string) {
	t.Helper()
	sarConfig(t, root, `fake_script = "script.json"`, `fake_script = "missing.json"`)
}

func sarTask(t *testing.T, root, id string) store.Task {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// sarWantResolved checks that g1/a is published with the resolution, on the remote's main.
func sarWantResolved(t *testing.T, root, bare string) {
	t.Helper()
	if tk := sarTask(t, root, "g1/a"); tk.Status != store.TaskPublished || tk.Reason != "" {
		t.Fatalf("g1/a = %s (%s), want published", tk.Status, tk.Reason)
	}
	if got := gitC(t, bare, "show", "refs/heads/review/g1/a:a.txt"); got != "resolved" {
		t.Errorf("published a.txt = %q, want the resolution", got)
	}
	if gitC(t, bare, "merge-base", "main", "review/g1/a") != gitC(t, bare, "rev-parse", "main") {
		t.Error("published g1/a does not hold the remote's main")
	}
}

// sarWantBlocked checks that g1/a is an approved publish block naming the resolver's failure,
// with its branch at head and nothing pushed.
func sarWantBlocked(t *testing.T, root, bare, head string) {
	t.Helper()
	tk := sarTask(t, root, "g1/a")
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "cannot reconcile a.txt") || tk.PublishBlocked == 0 || !tk.Approved {
		t.Errorf("g1/a = %s (%q) publish blocked %d approved %v, want a publish block with the resolver's failure", tk.Status, tk.Reason, tk.PublishBlocked, tk.Approved)
	}
	if got := gitC(t, root, "rev-parse", "mill/g1/a"); got != head {
		t.Errorf("mill/g1/a = %s, want unchanged %s", got, head)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/a"]; ok {
		t.Error("g1/a was pushed although its resolution failed")
	}
}

func TestReviewApproveResolvesBaseConflictAndPublishes(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, `{`+sarResolve+`}`)
	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitOK || r.stderr != "" {
		t.Fatalf("approve: %+v", r)
	}
	sarWantResolved(t, root, bare)
	for _, want := range []string{"Published g1/a as review/g1/a on origin at ", ", moved onto main.", "Next: open a pull request from review/g1/a into main."} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
}

func TestReviewApproveFailedResolutionBlocksTaskAndExitsNonZero(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, sarGiveUp)
	head := gitC(t, root, "rev-parse", "mill/g1/a")
	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/a is blocked: ") || !strings.Contains(r.stderr, "cannot reconcile a.txt") ||
		!strings.Contains(r.stderr, "mill task retry g1/a") {
		t.Fatalf("approve: %+v", r)
	}
	sarWantBlocked(t, root, bare, head)
}

func TestReviewApproveConflictWithoutRunnerLeavesTaskUnapproved(t *testing.T) {
	t.Parallel()
	root, _ := sarConflict(t, sarGiveUp)
	sarNoRunner(t, root)
	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "the resolver cannot run") || !strings.Contains(r.stderr, "missing.json") {
		t.Fatalf("approve: %+v", r)
	}
	assertNotApproved(t, root, "g1/a")
	if tk := sarTask(t, root, "g1/a"); tk.Status != store.TaskVerified {
		t.Errorf("g1/a = %s (%s), want verified", tk.Status, tk.Reason)
	}
}

func TestReviewApproveGoalGoesOnAfterBaseConflict(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, resolver string
		flags          []string
		code           int
	}{
		{"resolved", `{` + sarResolve + `}`, nil, ExitOK},
		{"not resolved", sarGiveUp, nil, ExitError},
		{"resolved without the combined check", `{` + sarResolve + `}`, []string{"--no-combined"}, ExitOK},
		{"not resolved without the combined check", sarGiveUp, []string{"--no-combined"}, ExitError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root, bare := sarConflict(t, tc.resolver)
			head := gitC(t, root, "rev-parse", "mill/g1/a")
			r := run(t, root, nil, append([]string{"review", "approve", "--goal", "g1"}, tc.flags...)...)
			if r.code != tc.code || !strings.Contains(r.stdout, "Published g1/b ") || !strings.Contains(r.stdout, "approved g1/c: queued; ") {
				t.Fatalf("approve --goal: %+v", r)
			}
			if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/b"]; !ok {
				t.Error("g1/b is not on the remote")
			}
			if tc.code == ExitOK {
				sarWantResolved(t, root, bare)
			} else {
				sarWantBlocked(t, root, bare, head)
			}
		})
	}
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestReviewApproveGoalChecksTasksWithoutBaseConflictTogether(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := siblingsRepo(t)
	script := `{"tasks": {"g1/c": {"resolver": [{"output": {"summary": "s", "resolved": ["other.go"]}, "files": {"other.go": "package p\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	f := forge(t, bare)
	forgeCommit(t, f, "other.go", "package p\n\nvar Forge int\n", "conflicting other.go")
	gitC(t, f, "push", "-q", "origin", "main")

	r := groupBRun(t, root, "review", "approve", "--goal", "g1")
	if r.code != ExitError || !strings.Contains(r.stderr, "combined check: g1/b conflicts with g1/a: ") || !strings.Contains(r.stdout, "Published g1/c ") {
		t.Fatalf("approve --goal: %+v", r)
	}
	refs := remoteRefs(t, bare)
	if refs["refs/heads/review/g1/a"] != "" || refs["refs/heads/review/g1/b"] != "" || refs["refs/heads/review/g1/c"] == "" {
		t.Errorf("remote refs = %v, want only g1/c published", refs)
	}
}

// sarRebaseB moves g1/b, which changes only b.txt, onto the remote's main, as if it had started
// there, and returns that main.
func sarRebaseB(t *testing.T, root string) string {
	t.Helper()
	gitC(t, root, "fetch", "-q", "origin")
	tip := gitC(t, root, "rev-parse", "origin/main")
	sarEditB(t, root, func(wt string, br *store.Branch) {
		gitC(t, wt, "rebase", "-q", "--onto", tip, br.StartSHA)
		br.BaseSHA, br.StartSHA = tip, tip
	})
	return tip
}

// sarCommitB adds a commit that writes body to file to the branch of g1/b.
func sarCommitB(t *testing.T, root, file, body string) {
	t.Helper()
	sarEditB(t, root, func(wt string, _ *store.Branch) { forgeCommit(t, wt, file, body, "b writes "+file) })
}

// sarEditB runs edit in g1/b's worktree and records the branch it leaves, gated at its head.
func sarEditB(t *testing.T, root string, edit func(wt string, br *store.Branch)) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	br, err := s.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	edit(br.Worktree, &br)
	br.HeadSHA = gitC(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

func TestReviewApproveGoalPublishesSiblingThatStartedFromTheNewBase(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, `{`+sarResolve+`}`)
	tip := sarRebaseB(t, root)

	r := run(t, root, nil, "review", "approve", "--goal", "g1")
	if r.code != ExitOK || strings.Contains(r.stderr, "conflicts with") || !strings.Contains(r.stdout, "Published g1/b ") {
		t.Fatalf("approve --goal: %+v", r)
	}
	sarWantResolved(t, root, bare)
	if tk := sarTask(t, root, "g1/b"); tk.Status != store.TaskPublished {
		t.Errorf("g1/b = %s (%s), want published", tk.Status, tk.Reason)
	}
	if got := gitC(t, bare, "diff", "--name-only", tip, "review/g1/b"); got != "b.txt" {
		t.Errorf("published g1/b changes %q, want only b.txt", got)
	}
}

func TestReviewApproveGoalHoldsBackClashWithSiblingThatStartedFromTheNewBase(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, `{`+sarResolve+`}`)
	sarRebaseB(t, root)
	sarCommitB(t, root, "a.txt", "from b\n") // merges cleanly with the base, clashes with g1/a

	r := run(t, root, nil, "review", "approve", "--goal", "g1")
	if r.code != ExitError || !strings.Contains(r.stderr, "combined check: g1/b conflicts with g1/a: merge conflict in a.txt; not publishing them.") {
		t.Fatalf("approve --goal: %+v", r)
	}
	refs := remoteRefs(t, bare)
	if refs["refs/heads/review/g1/a"] != "" || refs["refs/heads/review/g1/b"] != "" {
		t.Errorf("remote refs = %v, want neither g1/a nor g1/b published", refs)
	}
}

func TestReviewApproveGoalHoldsBackSiblingClashOfBaseConflictingTask(t *testing.T) {
	t.Parallel()
	root, bare := sarConflict(t, `{`+sarResolve+`}`)
	// g1/b adds its own a.txt, so it clashes with g1/a and with the base.
	sarCommitB(t, root, "a.txt", "from b\n")

	r := run(t, root, nil, "review", "approve", "--goal", "g1")
	if r.code != ExitError || !strings.Contains(r.stderr, "combined check: g1/b conflicts with g1/a: merge conflict in a.txt; not publishing them.") {
		t.Fatalf("approve --goal: %+v", r)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		if _, ok := remoteRefs(t, bare)["refs/heads/review/"+id]; ok {
			t.Errorf("%s was published although it clashes with its sibling", id)
		}
		if tk := sarTask(t, root, id); tk.Status != store.TaskVerified {
			t.Errorf("%s = %s (%s), want verified", id, tk.Status, tk.Reason)
		}
	}
}

func TestReviewApproveKeepsClaimThroughMoveAndReleasesIt(t *testing.T) {
	t.Parallel()
	// The claim is read while the resolver runs, or after the move while the publish hook runs.
	for _, step := range []string{"resolver", "publish hook"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			l := newApproveLatch(t)
			resolver := `{` + sarResolve + `}`
			if step == "resolver" {
				sh, err := json.Marshal(l.script())
				if err != nil {
					t.Fatal(err)
				}
				resolver = `{"shell": ` + string(sh) + `, ` + sarResolve + `}`
			}
			root, bare := sarConflict(t, resolver)
			if step == "publish hook" {
				sarConfig(t, root, `check_cmd = "true"`, "check_cmd = \"true\"\non_publish = \"\"\""+l.script()+"\"\"\"")
			}
			c, r := approveWithLatch(t, root, "g1/a", l)
			if r.code != ExitOK {
				t.Fatalf("approve: %+v", r)
			}
			if !strings.HasPrefix(c.Activity, "approve: ") {
				t.Errorf("claim during the %s = %+v, want the approval's", step, c)
			}
			sarWantResolved(t, root, bare)
			claims, err := openTestStore(t, root).ClaimedTasks(context.Background())
			if err != nil || len(claims) != 0 {
				t.Errorf("claims after the command = %+v, %v; want none", claims, err)
			}
		})
	}
}
