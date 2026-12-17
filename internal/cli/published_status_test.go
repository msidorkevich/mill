package cli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

var cpsCIStatuses = []string{store.TaskCIGreen, store.TaskCIRed}

// cpsStoreRepo is a repo with one approved goal g1 whose tasks have the given statuses, in
// order, named a, b, c and so on.
func cpsStoreRepo(t *testing.T, statuses ...string) (string, *store.Store) {
	t.Helper()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []taskspec.Spec
	for i := range statuses {
		id := string(rune('a' + i))
		specs = append(specs, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do it", Acceptance: []string{"done"},
			Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: []string{}})
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: specs}); err != nil {
		t.Fatal(err)
	}
	for i, st := range statuses {
		if st != store.TaskPending {
			storetest.SetStatus(t, s, g.ID+"/"+specs[i].ID, st)
		}
	}
	return root, s
}

func TestReviewShowsCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	root, shas := ciDisplaySetup(t)
	ciDisplaySeed(t, root, "g1/a", shas["g1/a"], "success", "")
	ciDisplaySeed(t, root, "g1/b", shas["g1/b"], "failure", "")
	setStatus(t, root, "g1/a", store.TaskCIGreen)
	setStatus(t, root, "g1/b", store.TaskCIRed)

	r := run(t, root, nil, "review")
	if r.code != ExitOK {
		t.Fatalf("review: %+v", r)
	}
	for id, want := range map[string]struct{ status, ci string }{
		"g1/a": {store.TaskCIGreen, "success"},
		"g1/b": {store.TaskCIRed, "failure"},
	} {
		var row []string
		for _, line := range strings.Split(r.stdout, "\n") {
			if f := strings.Fields(line); len(f) > 1 && f[0] == id {
				row = f
			}
		}
		if row == nil || row[1] != want.status || !slices.Contains(row, "review/"+id) {
			t.Errorf("%s row = %v, want status %s and its branch:\n%s", id, row, want.status, r.stdout)
		}
		if got := ciDisplayColumn(t, r.stdout, id); !strings.Contains(got, want.ci) {
			t.Errorf("%s CI column = %q, want %s:\n%s", id, got, want.ci, r.stdout)
		}
		if sh := run(t, root, nil, "review", "show", id); sh.code != ExitOK || !strings.Contains(sh.stdout, want.status) {
			t.Errorf("review show %s lacks %s: %+v", id, want.status, sh)
		}
	}
}

func TestWatchSummaryCountsCIGreenAndCIRed(t *testing.T) {
	t.Parallel()
	root, _ := cpsStoreRepo(t, store.TaskPublished, store.TaskCIGreen, store.TaskCIGreen, store.TaskCIRed)
	r := run(t, root, nil, "watch", "--once")
	if r.code != ExitOK || !strings.Contains(r.stdout, "1 published, 2 ci-green, 1 ci-red") {
		t.Fatalf("watch: %+v", r)
	}
}

func TestCIGreenAndCIRedGoalsStayWatched(t *testing.T) {
	t.Parallel()
	for _, st := range cpsCIStatuses {
		_, s := cpsStoreRepo(t, st, st, store.TaskLanded)
		ctx := context.Background()
		for name, list := range map[string]func(context.Context, *store.Store) ([]store.Goal, error){
			"keep": watchedGoals, "run": runWatchedGoals,
		} {
			goals, err := list(ctx, s)
			if err != nil || len(goals) != 1 || goals[0].ID != "g1" {
				t.Errorf("%s: %s watches %+v, %v; want g1", st, name, goals, err)
			}
		}
		if ok, err := publishedOrQueued(ctx, s, "g1"); err != nil || !ok {
			t.Errorf("%s: publishedOrQueued = %v, %v; want true", st, ok, err)
		}
		task, err := s.GetTask(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		if acts, err := syncActsOn(ctx, s, task); err != nil || !acts {
			t.Errorf("%s: syncActsOn = %v, %v; want true", st, acts, err)
		}
	}
}

func TestHookRunAcceptsCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	root, dir := hookStatusRepo(t, true)
	hookStatusWrite(t, dir, hookStatusPending)
	for _, st := range cpsCIStatuses {
		setStatus(t, root, "g1/a", st)
		r := run(t, root, nil, "hook", "run", "g1/a", "--event", "status")
		if r.code != ExitOK {
			t.Errorf("hook run on a %s task: %+v", st, r)
		}
	}
}

func TestApproveGoalAcceptsCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	for _, st := range cpsCIStatuses {
		root, bare, sha := pubSkipRepo(t)
		setStatus(t, root, "g2/a", st)
		r := run(t, root, nil, "review", "approve", "--goal", "g2")
		if r.code != ExitOK || !strings.Contains(r.stdout, "g2/a: already published at ") || !strings.Contains(r.stdout, "Published g2/b ") {
			t.Errorf("approve --goal with a %s parent: %+v", st, r)
		}
		if got := remoteRefs(t, bare)["refs/heads/review/g2/a"]; got != sha {
			t.Errorf("review/g2/a moved from %s to %s", sha, got)
		}
	}
}

func TestSyncLandsCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	setStatus(t, root, "g2/a", store.TaskCIGreen)
	setStatus(t, root, "g2/b", store.TaskCIRed)
	f := forge(t, bare)
	gitC(t, f, "fetch", "-q", "origin")
	gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g2/b", "origin/review/g2/b")
	gitC(t, f, "push", "-q", "origin", "main")

	r := run(t, root, nil, "sync", "--json")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	var doc struct {
		Landed []struct {
			TaskID string `json:"task_id"`
		} `json:"landed"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || len(doc.Landed) != 2 {
		t.Fatalf("landed = %+v, %v\n%s", doc.Landed, err, r.stdout)
	}
}
