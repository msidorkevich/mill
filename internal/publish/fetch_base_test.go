package publish

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// landedParentFixture is a task e whose dependency d landed, still based on d's branch, with
// o.baseTip at the base branch as last fetched.
func landedParentFixture(t *testing.T) (o Options, bare, oldTip string) {
	t.Helper()
	o, bare, _ = fixture(t)
	ctx := context.Background()
	s, root := o.Store, o.Paths.Root
	oldTip = git(t, root, "rev-parse", "HEAD")
	pl := plan.Plan{Goal: "fetch base", Tasks: []taskspec.Spec{
		{ID: "d", Title: "Task d", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "e", Title: "Task e", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"d"}},
	}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "fetch base", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, g.ID+"/d", store.TaskLanded)

	wt := filepath.Join(t.TempDir(), "e")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/e", wt, oldTip)
	head := ldCommit(t, wt, "e.txt")
	ldVerified(t, s, store.Branch{TaskID: g.ID + "/e", Name: "mill/" + g.ID + "/e", Base: "mill/" + g.ID + "/d",
		BaseSHA: oldTip, StartSHA: oldTip, HeadSHA: head, GateSHA: head, Worktree: wt})
	o.TaskID = g.ID + "/e"
	o.baseTip = oldTip
	return o, bare, oldTip
}

// landOnRemote commits file to the remote's main from a separate clone, so the repository's
// origin/main stays at its last fetch.
func landOnRemote(t *testing.T, bare, file string) string {
	t.Helper()
	clone := filepath.Join(t.TempDir(), "clone")
	git(t, filepath.Dir(clone), "clone", "-q", "-b", "main", bare, clone)
	git(t, clone, "config", "user.email", "t@example.com")
	git(t, clone, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(clone, file), []byte(file+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, clone, "add", file)
	git(t, clone, "commit", "-q", "-m", "land "+file)
	git(t, clone, "push", "-q", "origin", "main")
	return git(t, clone, "rev-parse", "HEAD")
}

func TestPublishAfterLandingBuildsOnFetchedRemoteBase(t *testing.T) {
	t.Parallel()
	o, bare, oldTip := landedParentFixture(t)
	landed := landOnRemote(t, bare, "landed.txt")
	if landed == oldTip {
		t.Fatal("fixture did not advance the remote base")
	}

	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatalf("Publish = %v", err)
	}
	if res.Parent != landed {
		t.Errorf("published commit parent = %s, want the remote base tip %s (stale tip was %s)", res.Parent, landed, oldTip)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/"+o.TaskID+"^"); got != landed {
		t.Errorf("pushed commit's parent = %s, want %s", got, landed)
	}
	files := git(t, bare, "ls-tree", "-r", "--name-only", "refs/heads/review/"+o.TaskID)
	if !strings.Contains(files, "landed.txt") || !strings.Contains(files, "e.txt") {
		t.Errorf("published tree has %q, want the landed change landed.txt and e.txt", files)
	}
}

func TestPublishAfterLandingFailedFetchNamesRemote(t *testing.T) {
	t.Parallel()
	o, bare, _ := landedParentFixture(t)
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	_, err := Publish(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") {
		t.Fatalf("Publish with an unreachable remote = %v, want an error naming the fetch of origin", err)
	}
}
