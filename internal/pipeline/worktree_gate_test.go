package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// wtGateStatus returns `git status --porcelain --untracked-files=all` of the task's worktree.
func wtGateStatus(t *testing.T, e *env, id string) (string, string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.p.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	st, err := gitx.Run(ctx, br.Worktree, "status", "--porcelain", "--untracked-files=all")
	if err != nil {
		t.Fatal(err)
	}
	return st, br.Worktree
}

// wtGateFindings returns the findings of the task's latest failed attempt.
func wtGateFindings(t *testing.T, e *env, id string) []prompt.Finding {
	t.Helper()
	f, err := LastFindings(context.Background(), e.p.Store, id)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// wtGateStrayFinding returns the finding about uncommitted changes the gate left, failing
// the test when there is none.
func wtGateStrayFinding(t *testing.T, e *env, id string) prompt.Finding {
	t.Helper()
	for _, f := range wtGateFindings(t, e, id) {
		if strings.Contains(f.Issue, "uncommitted changes") {
			return f
		}
	}
	t.Fatalf("no finding about uncommitted changes in %+v\n%s", wtGateFindings(t, e, id), e.out)
	return prompt.Finding{}
}

func wtGateOneAttempt(c *config.Config) { c.MaxAttempts = 1 }

func TestWorktreeGateUntrackedCoverageFileFailsAttempt(t *testing.T) {
	t.Parallel()
	// AUDIT.md Appendix A §4.6: the check writes coverage.out into the worktree.
	e := setup(t, `grep -q hello hello.txt && echo cov > coverage.out`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, wtGateOneAttempt)
	e.task(t, "cov")
	out := e.run(t, "cov")
	if out.Status == store.TaskVerified {
		t.Fatalf("task verified although the gate left coverage.out\n%s", e.out)
	}
	f := wtGateStrayFinding(t, e, "cov")
	for _, want := range []string{"coverage.out", "Commit them", "delete them", "build_outputs"} {
		if !strings.Contains(f.Issue, want) {
			t.Errorf("finding %q lacks %q", f.Issue, want)
		}
	}
	if f.Source != "gate" {
		t.Errorf("finding source = %q, want gate", f.Source)
	}
	if len(prompts(e.fake, runner.RoleVerifier)) != 0 {
		t.Error("verifier ran on an attempt whose gate left stray files")
	}
	st, wt := wtGateStatus(t, e, "cov")
	if st != "" {
		t.Fatalf("worktree not clean after the failure:\n%s", st)
	}
	if _, err := os.Stat(filepath.Join(wt, "coverage.out")); !os.IsNotExist(err) {
		t.Fatalf("coverage.out still in the worktree: %v", err)
	}
}

func TestWorktreeGateBuildOutputIsRemovedAndTaskVerifies(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt && echo cov > coverage.out && mkdir -p out/deep && echo o > out/deep/x`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) {
		c.MaxAttempts = 1
		c.BuildOutputs = []string{"coverage.out"}
		c.IgnoredPaths = []string{"out/"}
	})
	e.task(t, "built")
	out := e.run(t, "built")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	st, wt := wtGateStatus(t, e, "built")
	if st != "" {
		t.Fatalf("verified task's worktree not clean:\n%s", st)
	}
	for _, f := range []string{"coverage.out", "out/deep/x"} {
		if _, err := os.Stat(filepath.Join(wt, f)); !os.IsNotExist(err) {
			t.Errorf("%s still in the worktree: %v", f, err)
		}
	}
	files, err := gitx.Run(context.Background(), wt, "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(files, "coverage.out") || strings.Contains(files, "out/") {
		t.Fatalf("build outputs committed:\n%s", files)
	}
}

func TestWorktreeGateModifiedTrackedFileFailsAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt && echo changed >> README`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, wtGateOneAttempt)
	e.task(t, "tracked")
	out := e.run(t, "tracked")
	if out.Status == store.TaskVerified {
		t.Fatalf("task verified although the gate changed README\n%s", e.out)
	}
	if f := wtGateStrayFinding(t, e, "tracked"); !strings.Contains(f.Issue, "README") {
		t.Fatalf("finding %q does not name README", f.Issue)
	}
	st, wt := wtGateStatus(t, e, "tracked")
	if st != "" {
		t.Fatalf("worktree not clean after the failure:\n%s", st)
	}
	b, err := os.ReadFile(filepath.Join(wt, "README"))
	if err != nil || string(b) != "hi\n" {
		t.Fatalf("README = %q, %v; want the committed content", b, err)
	}
}

func TestWorktreeGateKeepsGitignoredFiles(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt && echo cache > cache.bin`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{
			"hello.txt":  "hello\n",
			".gitignore": ".mill/runs/\n.mill/mill.db*\ncache.bin\n",
		})},
		runner.RoleVerifier: {verdict("pass")},
	}, wtGateOneAttempt)
	e.task(t, "ignored")
	out := e.run(t, "ignored")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	st, wt := wtGateStatus(t, e, "ignored")
	if st != "" {
		t.Fatalf("verified task's worktree not clean:\n%s", st)
	}
	if b, err := os.ReadFile(filepath.Join(wt, "cache.bin")); err != nil || string(b) != "cache\n" {
		t.Fatalf("gitignored cache.bin = %q, %v; want it kept", b, err)
	}
}

func TestWorktreeGateKeepsGitignoredFilesWhenResettingStrayChanges(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt && echo cache > cache.bin && echo stray > stray.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{
			"hello.txt":  "hello\n",
			".gitignore": ".mill/runs/\n.mill/mill.db*\ncache.bin\n",
		})},
	}, wtGateOneAttempt)
	e.task(t, "reset")
	if out := e.run(t, "reset"); out.Status == store.TaskVerified {
		t.Fatalf("task verified although the gate left stray.txt\n%s", e.out)
	}
	if f := wtGateStrayFinding(t, e, "reset"); !strings.Contains(f.Issue, "stray.txt") || strings.Contains(f.Issue, "cache.bin") {
		t.Fatalf("finding = %q", f.Issue)
	}
	st, wt := wtGateStatus(t, e, "reset")
	if st != "" {
		t.Fatalf("worktree not clean after the failure:\n%s", st)
	}
	if _, err := os.Stat(filepath.Join(wt, "cache.bin")); err != nil {
		t.Fatalf("gitignored cache.bin removed by the reset: %v", err)
	}
}

func TestWorktreeGateStrayFilesAreNotCommittedByTheNextAttempt(t *testing.T) {
	t.Parallel()
	// The check leaves coverage.out until the implementer adds done.txt.
	e := setup(t, `grep -q hello hello.txt && { test -f done.txt || echo cov > coverage.out; }`, runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "hello\n"}),
			impl(map[string]string{"done.txt": "done\n"}),
		},
		runner.RoleVerifier: {verdict("pass")},
	}, nil)
	e.task(t, "next")
	out := e.run(t, "next")
	if out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 2 || !strings.Contains(ip[1], "coverage.out") || !strings.Contains(ip[1], "build_outputs") {
		t.Fatalf("second implementer prompt lacks the stray-file finding:\n%s", ip)
	}
	st, wt := wtGateStatus(t, e, "next")
	if st != "" {
		t.Fatalf("verified task's worktree not clean:\n%s", st)
	}
	files, err := gitx.Run(context.Background(), wt, "ls-tree", "-r", "--name-only", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(files, "coverage.out") {
		t.Fatalf("stray coverage.out committed:\n%s", files)
	}
}

func TestWorktreeGateVerifiedTaskWorktreeIsClean(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "clean")
	if out := e.run(t, "clean"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if st, _ := wtGateStatus(t, e, "clean"); st != "" {
		t.Fatalf("verified task's worktree not clean:\n%s", st)
	}
}

func TestWorktreeGateNeverRemovesPathsOutsideTheWorktree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	wt, _ := filepath.EvalSymlinks(root)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(wt, "link")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"../x", "link/file", "/etc/passwd", "."} {
		if p, err := insideWorktree(wt, rel); err == nil {
			t.Errorf("insideWorktree(%q) = %s, want a refusal", rel, p)
		}
	}
	if p, err := insideWorktree(wt, "link"); err != nil || p != filepath.Join(wt, "link") {
		t.Errorf("insideWorktree(link) = %s, %v; want the link itself", p, err)
	}
}

func TestWorktreeGateStrayFilesFailureIsNotReusedAsAPass(t *testing.T) {
	t.Parallel()
	// Attempt 2's implementer commits nothing, so its gate sees the same tree as attempt 1's,
	// whose command passed but left coverage.out. That gate must not count as a stored pass.
	e := setup(t, `grep -q hello hello.txt && echo cov > coverage.out`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(nil)},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "reuse")
	out := e.run(t, "reuse")
	if out.Status == store.TaskVerified {
		t.Fatalf("task verified on a reused pass of a gate that left coverage.out\n%s", e.out)
	}
	if strings.Contains(e.out.String(), "gate reused") {
		t.Fatalf("attempt 2 reused the gate of attempt 1:\n%s", e.out)
	}
	if len(prompts(e.fake, runner.RoleVerifier)) != 0 {
		t.Error("verifier ran although every gate left stray files")
	}
	_, wt := wtGateStatus(t, e, "reuse")
	tree, err := gitx.HeadTree(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.p.Store.PassedGate(context.Background(), tree, store.GateFingerprint(e.p.Cfg.CheckCmd, nil, e.p.Cfg.GateEnv, e.p.Cfg.TestReports)); err != nil || ok {
		t.Fatalf("stored pass for tree %s = %v, %v; want none", tree, ok, err)
	}
	if f := wtGateStrayFinding(t, e, "reuse"); !strings.Contains(f.Issue, "coverage.out") {
		t.Fatalf("finding %q does not name coverage.out", f.Issue)
	}
}

func TestWorktreeGateCleanPassIsStoredForReuse(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "stored")
	if out := e.run(t, "stored"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	_, wt := wtGateStatus(t, e, "stored")
	tree, err := gitx.HeadTree(context.Background(), wt)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := e.p.Store.PassedGate(context.Background(), tree, store.GateFingerprint(e.p.Cfg.CheckCmd, nil, e.p.Cfg.GateEnv, e.p.Cfg.TestReports)); err != nil || !ok {
		t.Fatalf("stored pass for tree %s = %v, %v; want one", tree, ok, err)
	}
}
