package syncer

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// baseConflictMoveBase commits file name with body to main and pushes it, moving the base.
func baseConflictMoveBase(t *testing.T, o Options, name, body string) {
	t.Helper()
	root := o.Paths.Root
	if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", name)
	git(t, root, "commit", "-q", "-m", "move base")
	git(t, root, "push", "-q", "origin", "main")
}

// baseConflictBranch makes task id's worktree write name with body, as a new commit that the
// branch row records as head and gate.
func baseConflictBranch(t *testing.T, o Options, id, name, body string) {
	t.Helper()
	ctx := context.Background()
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(br.Worktree, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, br.Worktree, "add", name)
	git(t, br.Worktree, "commit", "-q", "-m", "conflicting work")
	br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

// baseConflictPublish marks task id published at its head.
func baseConflictPublish(t *testing.T, o Options, id string) {
	t.Helper()
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, id, store.TaskPublished)
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	br.PublishedSHA = br.HeadSHA
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

func baseConflictWant(id string) BaseConflict {
	return BaseConflict{TaskID: id, Base: "main", Files: []string{"shared.txt"}, Command: "mill keep"}
}

// baseConflictSync runs a sync and checks that task id's branch is unchanged.
func baseConflictSync(t *testing.T, o Options, id string) Result {
	t.Helper()
	ctx := context.Background()
	before, _ := o.Store.GetBranch(ctx, id)
	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := o.Store.GetBranch(ctx, id)
	if after.HeadSHA != before.HeadSHA {
		t.Errorf("head of %s = %s, want unchanged %s", id, after.HeadSHA, before.HeadSHA)
	}
	if head := git(t, after.Worktree, "rev-parse", "HEAD"); head != before.HeadSHA {
		t.Errorf("git head of %s = %s, want unchanged %s", id, head, before.HeadSHA)
	}
	return res
}

// baseConflictGoal is a goal g1 with tasks a and b and task c depending on both, each verified
// on its own branch off main with one commit.
func baseConflictGoal(t *testing.T) Options {
	t.Helper()
	o, _ := fixture(t)
	ctx := context.Background()
	root := o.Paths.Root
	base := git(t, root, "rev-parse", "HEAD")
	pl := plan.Plan{Goal: "fan", Tasks: []taskspec.Spec{
		{ID: "a", Title: "Task a", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "b", Title: "Task b", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "c", Title: "Task c", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"a", "b"}},
	}}
	raw, _ := json.Marshal(pl)
	g, err := o.Store.CreateGoal(ctx, "fan", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b", "c"} {
		wt := filepath.Join(t.TempDir(), n)
		git(t, root, "worktree", "add", "-q", "-b", "mill/g1/"+n, wt, base)
		head := writeCommit(t, wt, n+".txt", "work on "+n)
		br := store.Branch{TaskID: "g1/" + n, Name: "mill/g1/" + n, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt}
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, o.Store, br.TaskID, store.TaskVerified)
	}
	return o
}

func TestSyncReportsPublishedTaskWithBaseConflict(t *testing.T) {
	t.Parallel()
	o := baseConflictGoal(t)
	baseConflictBranch(t, o, "g1/a", "shared.txt", "mine\n")
	baseConflictPublish(t, o, "g1/a")
	baseConflictMoveBase(t, o, "shared.txt", "theirs\n")
	res := baseConflictSync(t, o, "g1/a")
	if want := []BaseConflict{baseConflictWant("g1/a")}; !reflect.DeepEqual(res.Conflicting, want) {
		t.Fatalf("conflicting = %+v, want %+v", res.Conflicting, want)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"conflicting":[{"task_id":"g1/a","base":"main","files":["shared.txt"],"command":"mill keep"}]`) {
		t.Errorf("json = %s", raw)
	}
}

func TestSyncReportsPublishedFanInTaskWithBaseConflict(t *testing.T) {
	t.Parallel()
	o := baseConflictGoal(t)
	baseConflictBranch(t, o, "g1/c", "shared.txt", "mine\n")
	baseConflictPublish(t, o, "g1/c")
	storetest.SetStatus(t, o.Store, "g1/a", store.TaskLanded)
	storetest.SetStatus(t, o.Store, "g1/b", store.TaskLanded)
	baseConflictMoveBase(t, o, "shared.txt", "theirs\n")
	res := baseConflictSync(t, o, "g1/c")
	if want := []BaseConflict{baseConflictWant("g1/c")}; !reflect.DeepEqual(res.Conflicting, want) {
		t.Fatalf("conflicting = %+v, want %+v", res.Conflicting, want)
	}
}

func TestSyncDoesNotReportCleanPublishedTaskAsBaseConflict(t *testing.T) {
	t.Parallel()
	o := baseConflictGoal(t)
	baseConflictPublish(t, o, "g1/a")
	baseConflictMoveBase(t, o, "shared.txt", "theirs\n")
	res := baseConflictSync(t, o, "g1/a")
	if len(res.Conflicting) != 0 {
		t.Fatalf("conflicting = %+v, want none", res.Conflicting)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), "conflicting") {
		t.Errorf("json = %s, want no conflicting key", raw)
	}
}
