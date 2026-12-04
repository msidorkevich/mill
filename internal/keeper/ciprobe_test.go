package keeper

import (
	"context"
	"strings"
	"testing"
)

func TestCIProbeCommitMergesEveryReadyTaskOntoTheBase(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	o := e.o
	o.Goal = e.goal
	res, err := CIProbeCommit(context.Background(), o, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(res.Tasks, " ") != strings.Join(e.ids, " ") {
		t.Fatalf("merged tasks = %v, want %v", res.Tasks, e.ids)
	}
	if got := git(t, e.root, "rev-parse", "origin/main"); res.Base != got {
		t.Errorf("base = %s, want origin/main %s", res.Base, got)
	}
	for _, f := range []string{"a.txt", "b.txt", "shared.txt"} {
		git(t, e.root, "cat-file", "-e", res.SHA+":"+f)
	}
	for _, id := range append([]string{res.Base}, e.ids...) {
		ref := id
		if id != res.Base {
			ref = "mill/" + id
		}
		git(t, e.root, "merge-base", "--is-ancestor", ref, res.SHA)
	}
	e.assertNoThrowaway(t)
	if list := git(t, e.root, "worktree", "list", "--porcelain"); strings.Contains(list, ".ci-probe-") {
		t.Fatalf("CI probe worktree still listed:\n%s", list)
	}
}

func TestCIProbeCommitConflictNamesTheConflictingTasks(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	// b also writes a.txt, differently.
	br, err := e.o.Store.GetBranch(context.Background(), e.ids[1])
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "a.txt", "other\n", "clash")
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	o := e.o
	o.Goal = e.goal
	_, err = CIProbeCommit(context.Background(), o, "")
	if err == nil {
		t.Fatal("CIProbeCommit succeeded on conflicting tasks")
	}
	for _, want := range []string{e.ids[1] + " (mill/" + e.ids[1] + ") conflicts in a.txt with " + e.ids[0], "nothing was pushed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}
}
