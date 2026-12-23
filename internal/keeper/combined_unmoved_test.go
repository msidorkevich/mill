package keeper

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// landParent merges the branch of e.ids[0] into main and pushes it, then marks that task
// landed, as a sync would after its pull request merged.
func landParent(t *testing.T, e *combinedEnv) string {
	t.Helper()
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, e.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	git(t, e.root, "merge", "-q", "--no-ff", "-m", "land "+br.Name, br.Name)
	git(t, e.root, "push", "-q", "origin", "main")
	git(t, e.root, "fetch", "-q", "origin")
	storetest.SetStatus(t, e.o.Store, e.ids[0], store.TaskLanded)
	return strings.TrimSpace(git(t, e.root, "rev-parse", "HEAD"))
}

func unmovedSetup(t *testing.T) *combinedEnv {
	t.Helper()
	e := unmovedSetup0(t)
	// A stacked branch records its parent's branch as its base until it is moved.
	ctx := context.Background()
	for _, p := range [][2]int{{1, 0}, {4, 3}} {
		pb, err := e.o.Store.GetBranch(ctx, e.ids[p[1]])
		if err != nil {
			t.Fatal(err)
		}
		br, err := e.o.Store.GetBranch(ctx, e.ids[p[0]])
		if err != nil {
			t.Fatal(err)
		}
		br.Base, br.BaseSHA = pb.Name, pb.HeadSHA
		if err := e.o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	return e
}

func unmovedSetup0(t *testing.T) *combinedEnv {
	t.Helper()
	// a is the parent; b is stacked on a; c and d are independent; e is stacked on d.
	return cstSetup(t, "true", []cstTask{
		{local: "a", file: "a.txt"}, {local: "b", file: "b.txt", dep: "a"},
		{local: "c", file: "c.txt"}, {local: "d", file: "d.txt"}, {local: "e", file: "e.txt", dep: "d"}})
}

func TestCombinedLeavesOutBranchWhoseParentLandedUntilMoved(t *testing.T) {
	t.Parallel()
	e := unmovedSetup(t)
	ctx := context.Background()
	b, c, d, ee := e.ids[1], e.ids[2], e.ids[3], e.ids[4]
	tip := landParent(t, e)

	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed {
		t.Fatalf("result = %+v, want a passing check\nlog:\n%s", res, e.out)
	}
	if want := []string{c, d, ee}; !slices.Equal(res.Branches, want) {
		t.Fatalf("branches = %v, want %v (parents unlanded merge as before; %s left out)", res.Branches, want, b)
	}
	wantReason := "its parent landed; waiting to be moved onto main"
	if len(res.LeftOut) != 1 || res.LeftOut[0].Task != b || res.LeftOut[0].Reason != wantReason {
		t.Fatalf("left out = %+v, want %s with %q", res.LeftOut, b, wantReason)
	}
	if !strings.Contains(e.out.String(), b+" left out: "+wantReason) {
		t.Fatalf("log does not name %s as left out:\n%s", b, e.out)
	}
	for _, p := range res.Probes {
		if slices.Contains(p.Branches, b) {
			t.Fatalf("probe %v merged %s", p.Branches, b)
		}
	}

	// Moved onto master: the branch is included on the next check.
	br, err := e.o.Store.GetBranch(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	br.Base, br.BaseSHA = "main", tip
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	res, err = Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined after the move: %v\nlog:\n%s", err, e.out)
	}
	if res.Cached {
		t.Fatalf("the check after the move was served from the cache: %+v", res)
	}
	if want := []string{b, c, d, ee}; !slices.Equal(res.Branches, want) || len(res.LeftOut) != 0 {
		t.Fatalf("branches = %v left out = %+v, want %v and none", res.Branches, res.LeftOut, want)
	}
}

func TestCombinedLeftOutSetChangesCacheFingerprint(t *testing.T) {
	t.Parallel()
	e := unmovedSetup(t)
	landParent(t, e)
	first, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if first.Cached || len(first.LeftOut) != 1 {
		t.Fatalf("first = %+v, want a fresh check with one left out", first)
	}
	again, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Cached || len(again.LeftOut) != 1 {
		t.Fatalf("again = %+v, want the cached result still naming the left-out branch", again)
	}
}
