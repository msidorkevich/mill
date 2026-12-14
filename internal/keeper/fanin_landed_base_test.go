package keeper

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// landedFanInSetup is setupFanIn with both of c's dependencies landed on main and c rebuilt
// on the landed tip: c's branch base is main, it adds c.txt and changes fan.txt's second
// line, and it is published.
func landedFanInSetup(t *testing.T, checkCmd string, script runner.Script) *fanIn {
	t.Helper()
	f := setupFanIn(t, checkCmd, script)
	ctx := context.Background()
	s := f.o.Store
	git(t, f.root, "merge", "-q", "--no-ff", "-m", "land b", f.bBranch)
	git(t, f.root, "merge", "-q", "--no-ff", "-m", "land a", f.aBranch)
	landed := git(t, f.root, "rev-parse", "HEAD")
	git(t, f.root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, s, "g2/a", store.TaskLanded)
	storetest.SetStatus(t, s, "g2/b", store.TaskLanded)

	git(t, f.cWT, "reset", "-q", "--hard", landed)
	if err := os.WriteFile(filepath.Join(f.cWT, "c.txt"), []byte("c\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, f.cWT, "add", "c.txt")
	f.cHead = writeCommit(t, f.cWT, "fan.txt", "one\ntwo c\nthree\nfour\nfive a\n", "work on c")
	f.cBase, f.cStart = landed, landed
	if err := s.SaveBranch(ctx, store.Branch{TaskID: fanInID, Name: "mill/g2/c", Base: "main", BaseSHA: landed,
		StartSHA: landed, HeadSHA: f.cHead, GateSHA: f.cHead, Worktree: f.cWT}); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: f.o.Cfg, Paths: f.o.Paths, Host: f.o.Host, TaskID: fanInID}); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestKeepRestacksLandedFanInOntoBaseWithResolver(t *testing.T) {
	t.Parallel()
	const merged = "one\ntwo main c\nthree\nfour\nfive a\n"
	f := landedFanInSetup(t, "test -f c.txt && test -f b.txt && grep -q 'two main c' fan.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"fan.txt": merged})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	ctx := context.Background()
	before, _ := f.o.Store.GetBranch(ctx, fanInID)
	tip := writeCommit(t, f.root, "fan.txt", "one\ntwo main\nthree\nfour\nfive a\n", "main moves fan.txt")
	git(t, f.root, "push", "-q", "origin", "main")

	res := f.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].TaskID != fanInID || res.Rebased[0].OntoSHA != tip ||
		res.Rebased[0].ResolvedBy != ResolvedByAgent || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	if f.roleCalls(runner.RoleResolver) != 1 || f.gates(t) != 1 {
		t.Fatalf("resolver %d, gates %d\n%s", f.roleCalls(runner.RoleResolver), f.gates(t), f.out)
	}
	head := git(t, f.cWT, "rev-parse", "HEAD")
	if head == f.cHead || !f.isAncestor(t, tip, head) {
		t.Fatalf("head %s does not hold the base tip %s", head, tip)
	}
	if got := git(t, f.cWT, "show", "HEAD:fan.txt"); got+"\n" != merged {
		t.Fatalf("fan.txt = %q", got)
	}
	if len(res.Republished) != 1 || res.Republished[0].TaskID != fanInID {
		t.Fatalf("republished = %+v\n%s", res.Republished, f.out)
	}
	br, _ := f.o.Store.GetBranch(ctx, fanInID)
	if br.HeadSHA != head || br.Base != "main" || br.BaseSHA != tip || br.PublishedSHA == before.PublishedSHA ||
		br.PublishedSHA != res.Republished[0].SHA {
		t.Fatalf("branch = %+v, republished %+v", br, res.Republished[0])
	}
	// Publishing squashes: the published commit holds the new head's tree on top of the base tip.
	if got, want := git(t, f.root, "rev-parse", br.PublishedSHA+"^{tree}"), git(t, f.root, "rev-parse", head+"^{tree}"); got != want {
		t.Fatalf("published tree = %s, want the head's tree %s", got, want)
	}
	if !f.isAncestor(t, tip, br.PublishedSHA) {
		t.Fatalf("published sha %s does not hold the base tip %s", br.PublishedSHA, tip)
	}
	if got := git(t, f.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(fanInID)); got != br.PublishedSHA {
		t.Fatalf("review branch = %s, want %s", got, br.PublishedSHA)
	}
}

func TestKeepLeavesCleanLandedFanInUnchanged(t *testing.T) {
	t.Parallel()
	f := landedFanInSetup(t, "true", runner.Script{})
	ctx := context.Background()
	before, _ := f.o.Store.GetBranch(ctx, fanInID)
	writeCommit(t, f.root, "other.txt", "other\n", "main moves other.txt")
	git(t, f.root, "push", "-q", "origin", "main")

	res := f.pass(t)
	if len(res.Rebased) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	if len(f.fake.Calls()) != 0 {
		t.Fatalf("agent calls = %d", len(f.fake.Calls()))
	}
	if head := git(t, f.cWT, "rev-parse", "HEAD"); head != f.cHead {
		t.Fatalf("head = %s, want the old head %s", head, f.cHead)
	}
	br, _ := f.o.Store.GetBranch(ctx, fanInID)
	if br.HeadSHA != f.cHead || br.PublishedSHA != before.PublishedSHA {
		t.Fatalf("branch = %+v", br)
	}
}
