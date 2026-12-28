package fanin

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestMovedCountsDependencyLandedAfterLastRestack(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	fldGit(t, root, "init", "-q", "-b", "main")
	oldBase := fldCommit(t, root, "base")
	fldGit(t, root, "checkout", "-q", "-b", "dep")
	depHead := fldCommit(t, root, "dep")

	// The fan-in task was restacked onto the base while dep had not landed: it merges dep.
	fldGit(t, root, "checkout", "-q", "-b", "task", oldBase)
	fldGit(t, root, "merge", "-q", "--no-ff", "-m", "merge dep", "dep")
	start := fldGit(t, root, "rev-parse", "HEAD")
	head := fldCommit(t, root, "own")
	br := store.Branch{Name: "task", Base: "main", BaseSHA: oldBase, StartSHA: start, HeadSHA: head}

	// dep lands on the base through a merge commit.
	fldGit(t, root, "checkout", "-q", "main")
	fldGit(t, root, "merge", "-q", "--no-ff", "-m", "land dep", "dep")
	newBase := fldGit(t, root, "rev-parse", "HEAD")

	// The task restacked onto the new base: its own commit on top of it.
	fldGit(t, root, "checkout", "-q", "-b", "restacked", newBase)
	restackedHead := fldCommit(t, root, "own")
	restacked := store.Branch{Name: "task", Base: "main", BaseSHA: newBase, StartSHA: newBase, HeadSHA: restackedHead}

	target := func(landing string) Target {
		return Target{Onto: "origin/main", Base: "main", BaseSHA: newBase, Landed: true, Parents: []Parent{
			{ID: "g1/other", Landed: true},
			{ID: "g1/dep", Branch: "dep", Head: depHead, Landed: true, Landing: landing},
		}}
	}
	for _, c := range []struct {
		name    string
		landing string
		br      store.Branch
		want    bool
	}{
		{"landing unknown, head still merges dep onto the old base", "", br, true},
		{"landed in its own head (fast-forward), head still merges dep onto the old base", depHead, br, true},
		{"landed in a merge commit, head still merges dep onto the old base", newBase, br, true},
		{"head recorded on the new base but not on it", "", store.Branch{Name: "task", Base: "main", BaseSHA: newBase, StartSHA: start, HeadSHA: head}, true},
		{"restack already saw the landing, landing unknown", "", restacked, false},
		{"restack already saw the landing, landed in a merge commit", newBase, restacked, false},
	} {
		got, err := target(c.landing).Moved(ctx, root, c.br)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: moved = %v, want %v", c.name, got, c.want)
		}
	}

	// The deepest parent, deep, has not landed: the task is stacked on it and gets dep's
	// changes from the remote base branch tip once dep landed.
	fldGit(t, root, "checkout", "-q", "-b", "deep", oldBase)
	deepHead := fldCommit(t, root, "deep")

	// Before dep landed the task merged dep onto deep.
	fldGit(t, root, "checkout", "-q", "-b", "stacked", deepHead)
	fldGit(t, root, "merge", "-q", "--no-ff", "-m", "merge dep", "dep")
	stackedHead := fldCommit(t, root, "own")
	stacked := store.Branch{Name: "task", Base: "deep", BaseSHA: deepHead, StartSHA: deepHead, HeadSHA: stackedHead}

	// A restack after dep landed merged the remote base tip that holds the landing.
	fldGit(t, root, "checkout", "-q", "-b", "upstream-merged", deepHead)
	fldGit(t, root, "merge", "-q", "--no-ff", "-m", "merge origin/main (landed dependencies)", newBase)
	upstreamHead := fldCommit(t, root, "own")
	upstreamMerged := store.Branch{Name: "task", Base: "deep", BaseSHA: deepHead, StartSHA: deepHead, HeadSHA: upstreamHead}

	// The remote base branch moved on after that restack.
	fldGit(t, root, "checkout", "-q", "main")
	laterBase := fldCommit(t, root, "later")

	stackedTarget := func(landing, tip string) Target {
		return Target{Onto: "deep", Base: "deep", BaseSHA: deepHead, Parents: []Parent{
			{ID: "g1/deep", Branch: "deep", Head: deepHead, Deepest: true},
			{ID: "g1/dep", Branch: "dep", Head: depHead, Landed: true, Landing: landing},
		}, Upstream: &Parent{ID: "main", Branch: "origin/main", Head: tip}}
	}
	for _, c := range []struct {
		name    string
		landing string
		tip     string
		br      store.Branch
		want    bool
	}{
		{"deepest unlanded, head still merges dep from before it landed, landing unknown", "", newBase, stacked, true},
		{"deepest unlanded, head still merges dep from before it landed, landed in a merge commit", newBase, newBase, stacked, true},
		{"deepest unlanded, head still merges dep from before it landed, fast-forward landing", depHead, newBase, stacked, true},
		{"deepest unlanded, restack merged the remote tip holding the landing, landing unknown", "", newBase, upstreamMerged, false},
		{"deepest unlanded, restack merged the remote tip holding the landing, landed in a merge commit", newBase, newBase, upstreamMerged, false},
		{"deepest unlanded, restack merged the remote tip holding the landing, fast-forward landing", depHead, newBase, upstreamMerged, false},
		{"deepest unlanded, restack merged the landing and the remote moved on, landing unknown", "", laterBase, upstreamMerged, false},
	} {
		got, err := stackedTarget(c.landing, c.tip).Moved(ctx, root, c.br)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got != c.want {
			t.Errorf("%s: moved = %v, want %v", c.name, got, c.want)
		}
	}
}
