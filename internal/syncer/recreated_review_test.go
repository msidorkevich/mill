package syncer

import (
	"context"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// hmpLand lands task g1/a of e in a first sync with clean_on_land "all": merge merges its review
// on the remote, which deletes the branch there as a forge does. The sync's cleanup leaves no
// branch of it, local or remote.
func hmpLand(t *testing.T, e *trailerLandEnv, merge func(dir string)) {
	t.Helper()
	trailerLandForge(t, e, func(f string) {
		git(t, f, "fetch", "-q", "origin")
		merge(f)
	})
	git(t, e.bare, "branch", "-q", "-D", "review/g1/a")
	if res := trailerLandSync(t, e); len(res.Landed) != 1 || res.Landed[0].TaskID != "g1/a" {
		t.Fatalf("landed = %+v, want g1/a", res.Landed)
	}
}

func hmpPatchMerge(t *testing.T) func(dir string) {
	return func(f string) { git(t, f, "cherry-pick", "origin/review/g1/a") }
}

// hmpRemote is the commit of g1/a's review branch on the remote, "" when it is gone.
func hmpRemote(t *testing.T, e *trailerLandEnv) string {
	t.Helper()
	return git(t, e.bare, "for-each-ref", "--format=%(objectname)", "refs/heads/review/g1/a")
}

// hmpRepush re-creates g1/a's review branch on the remote at sha.
func hmpRepush(t *testing.T, e *trailerLandEnv, sha string) {
	t.Helper()
	git(t, e.o.Paths.Root, "push", "-q", "-f", "origin", sha+":refs/heads/review/g1/a")
}

func TestSyncCleansReviewBranchRecreatedAfterItsTaskLanded(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		mode string
		gone bool
	}{{"all", true}, {"local", false}, {"off", false}} {
		t.Run(c.mode, func(t *testing.T) {
			t.Parallel()
			e := trailerLandSetup(t, nil, "a")
			hmpLand(t, e, hmpPatchMerge(t))
			trailerLandGone(t, e, "g1/a")
			sha := e.br["g1/a"].PublishedSHA
			hmpRepush(t, e, sha)
			e.o.Cfg.CleanOnLand = c.mode

			res := trailerLandSync(t, e)
			if got := hmpRemote(t, e); (got == "") != c.gone {
				t.Errorf("remote review branch at %q, want gone = %v", got, c.gone)
			}
			removed := slices.ContainsFunc(res.Cleaned, func(x Cleaned) bool { return x.TaskID == "g1/a" && x.RemoteBranch == "review/g1/a" })
			if removed != c.gone || len(res.NotCleaned) != 0 {
				t.Errorf("cleaned = %+v, not cleaned = %+v", res.Cleaned, res.NotCleaned)
			}
		})
	}
}

func TestSyncKeepsRecreatedReviewBranchAtCommitMillDidNotPush(t *testing.T) {
	t.Parallel()
	e := trailerLandSetup(t, nil, "a")
	hmpLand(t, e, hmpPatchMerge(t))
	foreign := git(t, e.o.Paths.Root, "commit-tree", "-m", "more work", "-p", e.br["g1/a"].PublishedSHA, e.br["g1/a"].PublishedSHA+"^{tree}")
	hmpRepush(t, e, foreign)

	trailerLandSync(t, e)
	if got := hmpRemote(t, e); got != foreign {
		t.Errorf("remote review branch at %q, want it left at %s", got, foreign)
	}
}

func TestSyncKeepsRecreatedReviewBranchOfTrailerLanding(t *testing.T) {
	t.Parallel()
	e := trailerLandSetup(t, nil, "a")
	br := e.br["g1/a"]
	hmpLand(t, e, func(f string) {
		// The reviewer changed the commit: only its trailer proves the landing.
		git(t, f, "cherry-pick", "--no-commit", "origin/review/g1/a")
		writeCommit(t, f, "extra.txt", "work on g1/a\n\nMill-Task: g1/a\nMill-Repo: "+e.repoID)
	})
	// The operator checked and ran `mill clean`, then mill's push re-created the branch.
	git(t, e.o.Paths.Root, "worktree", "remove", "--force", br.Worktree)
	git(t, e.o.Paths.Root, "branch", "-q", "-D", br.Name)
	hmpRepush(t, e, br.PublishedSHA)

	res := trailerLandSync(t, e)
	if got := hmpRemote(t, e); got != br.PublishedSHA {
		t.Errorf("remote review branch at %q, want it kept at %s", got, br.PublishedSHA)
	}
	if len(res.Cleaned) != 0 || len(res.NotCleaned) != 0 {
		t.Errorf("cleaned = %+v, not cleaned = %+v, want nothing", res.Cleaned, res.NotCleaned)
	}
}

func TestSyncKeepsRecreatedReviewBranchWhileDependentIsBasedOnIt(t *testing.T) {
	t.Parallel()
	o, bare, _ := stackedForClean(t, store.TaskBlocked)
	ctx := context.Background()
	root := o.Paths.Root
	a, err := o.Store.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "push", "-q", "origin", a.HeadSHA+":refs/heads/review/g1/a")
	if err := o.Store.SetBranchPublished(ctx, "g1/a", "review/g1/a", a.HeadSHA); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, "g1/a", store.TaskLanded)
	git(t, root, "worktree", "remove", "--force", a.Worktree)
	git(t, root, "branch", "-q", "-D", a.Name)

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := gitx.RemoteBranchSHA(ctx, root, bare, "review/g1/a"); err != nil || !ok {
		t.Errorf("review branch deleted under a dependent still based on it (%v): %+v", err, res.Cleaned)
	}
}
