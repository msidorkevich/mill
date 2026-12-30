//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// tdseGoalRow returns goal id's line of `goal list` split into fields.
func tdseGoalRow(t *testing.T, root, id string) []string {
	t.Helper()
	r := run(t, root, nil, "goal", "list")
	if r.code != ExitOK {
		t.Fatalf("goal list: %+v", r)
	}
	for _, line := range strings.Split(r.stdout, "\n") {
		if f := strings.Fields(line); len(f) > 2 && f[0] == id {
			return f
		}
	}
	t.Fatalf("goal list has no %s:\n%s", id, r.stdout)
	return nil
}

// tdseGoalJSON returns goal id's entry of `goal list --json`.
func tdseGoalJSON(t *testing.T, root, id string) goalSummary {
	t.Helper()
	r := run(t, root, nil, "goal", "list", "--json", "--all")
	if r.code != ExitOK {
		t.Fatalf("goal list --json: %+v", r)
	}
	var doc struct {
		Goals []goalSummary `json:"goals"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("goal list --json: %v\n%s", err, r.stdout)
	}
	for _, g := range doc.Goals {
		if g.ID == id {
			return g
		}
	}
	t.Fatalf("goal list --json has no %s:\n%s", id, r.stdout)
	return goalSummary{}
}

// A goal stuck at approved 2/3 because its third task was rejected and replaced elsewhere
// lands once that task is dropped and sync runs.
func TestDroppingReplacedTaskAndSyncingLandsGoal(t *testing.T) {
	t.Parallel()
	root, bare := publishedGoal(t) // g1: a and b, and c depending on both, all verified
	ctx := context.Background()
	s := openTestStore(t, root)

	for _, args := range [][]string{
		{"review", "approve", "g1/a", "g1/b"},
		{"review", "reject", "g1/c", "-m", "wrong approach"},
	} {
		if r := run(t, root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	f := forge(t, bare)
	mergeReview(t, f, "g1/a")
	mergeReview(t, f, "g1/b")
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("sync before drop: %+v", r)
	}

	for id, want := range map[string]string{"g1/a": store.TaskLanded, "g1/b": store.TaskLanded, "g1/c": store.TaskBlocked} {
		if st, why := tdropStatus(t, root, id); st != want {
			t.Fatalf("setup: %s = %s (%q), want %s", id, st, why, want)
		}
	}
	// g1/c is blocked and nothing serves g1, so the list shows the derived status blocked.
	if row := tdseGoalRow(t, root, "g1"); row[1] != store.GoalBlocked || row[2] != "2/3" {
		t.Fatalf("goal list before drop = %v, want blocked 2/3", row)
	}

	br, err := s.GetBranch(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(br.Worktree); err != nil {
		t.Fatalf("setup: worktree of g1/c: %v", err)
	}
	if !gitx.BranchExists(ctx, root, br.Name) {
		t.Fatalf("setup: branch %s missing", br.Name)
	}

	if r := run(t, root, nil, "task", "drop", "g1/c", "-m", "replaced by g43"); r.code != ExitOK {
		t.Fatalf("drop: %+v", r)
	}
	if r := run(t, root, nil, "sync"); r.code != ExitOK || !strings.Contains(r.stdout, "Goals landed: g1") {
		t.Fatalf("sync after drop: %+v", r)
	}

	g, err := s.GetGoal(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalLanded {
		t.Errorf("goal status = %s, want landed", g.Status)
	}
	if j := tdseGoalJSON(t, root, "g1"); j.Status != store.GoalLanded || j.TasksTotal != 3 || j.TasksVerified != 3 || j.TasksDropped != 1 {
		t.Errorf("goal list --json = %+v, want landed 3/3 with 1 dropped", j)
	}
	if _, err := os.Stat(br.Worktree); !os.IsNotExist(err) {
		t.Errorf("worktree %s still exists (stat err %v)", br.Worktree, err)
	}
	if gitx.BranchExists(ctx, root, br.Name) {
		t.Errorf("branch %s still exists", br.Name)
	}
	if d := tdropEvent(t, s, "g1/c", "task-dropped"); d["reason"] != "replaced by g43" {
		t.Errorf("task-dropped event = %v, want reason %q", d, "replaced by g43")
	}
}
