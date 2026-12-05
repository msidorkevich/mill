package gitx

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestFirstParentCommitsListsMergesWithParentsOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	id := []string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}
	g := func(args ...string) string { return mustRun(t, ctx, r, append(id, args...)...) }
	base := g("rev-parse", "HEAD")
	g("checkout", "-q", "-b", "side")
	g("commit", "-q", "--allow-empty", "-m", "side")
	side := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	g("merge", "-q", "--no-ff", "-m", "m1", "side")
	m1 := g("rev-parse", "HEAD")
	g("commit", "-q", "--allow-empty", "-m", "plain")
	plain := g("rev-parse", "HEAD")

	got, err := FirstParentCommits(ctx, r, base, plain)
	if err != nil {
		t.Fatal(err)
	}
	want := []Commit{{SHA: m1, Parents: []string{base, side}}, {SHA: plain, Parents: []string{m1}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("FirstParentCommits = %+v, want %+v", got, want)
	}
	if got, err := FirstParentCommits(ctx, r, plain, plain); err != nil || len(got) != 0 {
		t.Errorf("empty range = %+v, %v", got, err)
	}
}

func TestFirstParentCommitsForMergeCheckFailsWhenFromIsNotAnAncestor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	r := repo(t)
	id := []string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}
	g := func(args ...string) string { return mustRun(t, ctx, r, append(id, args...)...) }
	base := g("rev-parse", "HEAD")
	g("checkout", "-q", "-b", "side")
	g("commit", "-q", "--allow-empty", "-m", "side")
	side := g("rev-parse", "HEAD")
	g("checkout", "-q", "main")
	g("commit", "-q", "--allow-empty", "-m", "main")
	head := g("rev-parse", "HEAD")
	_, err := FirstParentCommits(ctx, r, side, head)
	if err == nil || !strings.Contains(err.Error(), "is not an ancestor") {
		t.Fatalf("FirstParentCommits(non-ancestor) = %v", err)
	}
	if _, err := FirstParentCommits(ctx, r, base, head); err != nil {
		t.Errorf("ancestor: %v", err)
	}
}

func TestFetchRemoteCommitFetchesMissingCommitForMergeCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	other := repo(t)
	id := []string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}
	mustRun(t, ctx, other, append(id, "commit", "-q", "--allow-empty", "-m", "new")...)
	sha := mustRun(t, ctx, other, "rev-parse", "HEAD")
	mustRun(t, ctx, other, "branch", "review/x")

	local := filepath.Join(t.TempDir(), "local")
	mustRun(t, ctx, t.TempDir(), "init", "-q", local)
	mustRun(t, ctx, local, "remote", "add", "origin", other)
	if err := FetchRemoteCommit(ctx, local, "origin", "review/x", sha); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, local, "cat-file", "-e", sha+"^{commit}"); err != nil {
		t.Errorf("commit not fetched: %v", err)
	}
	if out := mustRun(t, ctx, local, "for-each-ref"); out != "" {
		t.Errorf("fetch created refs: %q", out)
	}
	missing := strings.Repeat("1", 40)
	if err := FetchRemoteCommit(ctx, local, "origin", "review/x", missing); err == nil {
		t.Error("a commit the branch does not have was reported as fetched")
	}
}
