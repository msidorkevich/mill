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

var cpsCIStatuses = []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable}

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

func TestReviewShowsCIGreenCIRedAndMergeableTasks(t *testing.T) {
	t.Parallel()
	root, shas := ciDisplaySetup(t)
	ciDisplaySeed(t, root, "g1/a", shas["g1/a"], "success", "")
	ciDisplaySeed(t, root, "g1/b", shas["g1/b"], "failure", "")
	setStatus(t, root, "g1/a", store.TaskCIGreen)
	setStatus(t, root, "g1/b", store.TaskCIRed)

	check := func(wants map[string]struct{ status, ci string }) {
		t.Helper()
		r := run(t, root, nil, "review")
		if r.code != ExitOK {
			t.Fatalf("review: %+v", r)
		}
		for id, want := range wants {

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
	check(map[string]struct{ status, ci string }{
		"g1/a": {store.TaskCIGreen, "success"},
		"g1/b": {store.TaskCIRed, "failure"},
	})
	setStatus(t, root, "g1/a", store.TaskMergeable)
	check(map[string]struct{ status, ci string }{
		"g1/a": {store.TaskMergeable, "success"},
	})
}

func TestWatchSummaryCountsCIGreenCIRedAndMergeable(t *testing.T) {
	t.Parallel()
	root, _ := cpsStoreRepo(t, store.TaskPublished, store.TaskCIGreen, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable)
	r := run(t, root, nil, "watch", "--once")
	if r.code != ExitOK || !strings.Contains(r.stdout, "1 published, 2 ci-green, 1 ci-red, 1 mergeable") {
		t.Fatalf("watch: %+v", r)
	}
}

func TestCIGreenCIRedAndMergeableGoalsStayWatched(t *testing.T) {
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

func TestHookRunAcceptsCIGreenCIRedAndMergeableTasks(t *testing.T) {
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

func TestApproveGoalAcceptsCIGreenCIRedAndMergeableTasks(t *testing.T) {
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

func TestSyncLandsCIGreenCIRedAndMergeableTasks(t *testing.T) {
	t.Parallel()
	for _, parent := range []string{store.TaskCIGreen, store.TaskMergeable} {
		t.Run(parent, func(t *testing.T) {
			t.Parallel()
			syncLandsStacked(t, parent)
		})
	}
}

// syncLandsStacked merges a published chain whose parent task has status parent and whose
// child is ci-red, and checks that `mill sync` lands both.
func syncLandsStacked(t *testing.T, parent string) {
	t.Helper()
	root, bare := chainPublished(t, true)
	setStatus(t, root, "g2/a", parent)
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

func TestTaskListFiltersMergeableTasks(t *testing.T) {
	t.Parallel()
	root, _ := cpsStoreRepo(t, store.TaskPublished, store.TaskMergeable, store.TaskCIGreen)
	r := run(t, root, nil, "task", "list", "--status", "mergeable")
	if r.code != ExitOK {
		t.Fatalf("task list: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("want the header and one task:\n%s", r.stdout)
	}
	if f := strings.Fields(lines[1]); len(f) < 2 || f[0] != "g1/b" || f[1] != store.TaskMergeable {
		t.Errorf("row = %v, want g1/b mergeable", f)
	}
}

func TestRepublishRefusalNamesMergeable(t *testing.T) {
	t.Parallel()
	root, _ := cpsStoreRepo(t, store.TaskPending)
	r := run(t, root, nil, "task", "republish", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "only a published, ci-green, ci-red or mergeable task can be pushed again") {
		t.Errorf("republish: %+v", r)
	}
}
