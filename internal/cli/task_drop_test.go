package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// tdropEvent returns the data of id's last event of kind, failing when there is none.
func tdropEvent(t *testing.T, s *store.Store, id, kind string) map[string]string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == kind {
			var d map[string]string
			if err := json.Unmarshal(evs[i].Data, &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("%s has no %s event: %+v", id, kind, evs)
	return nil
}

// tdropStatus returns id's status and reason.
func tdropStatus(t *testing.T, root, id string) (string, string) {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status, tk.Reason
}

func TestTaskDropBlockedTaskRemovesWorktreeAndBranch(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	ctx := context.Background()
	s := openTestStore(t, root)
	br, err := s.GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	if !gitx.BranchExists(ctx, root, br.Name) {
		t.Fatalf("setup: branch %s missing", br.Name)
	}

	r := run(t, root, nil, "task", "drop", "solo", "-m", "superseded by another approach")
	if r.code != ExitOK {
		t.Fatalf("drop: %+v", r)
	}
	for _, want := range []string{"dropped solo: superseded by another approach", "removed worktree " + br.Worktree, "deleted branch " + br.Name} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	if _, err := os.Stat(br.Worktree); !os.IsNotExist(err) {
		t.Errorf("worktree %s still exists (stat err %v)", br.Worktree, err)
	}
	if gitx.BranchExists(ctx, root, br.Name) {
		t.Errorf("branch %s still exists", br.Name)
	}
	if st, why := tdropStatus(t, root, "solo"); st != store.TaskDropped || why != "superseded by another approach" {
		t.Errorf("status = %s (%q), want dropped with the reason", st, why)
	}
	d := tdropEvent(t, s, "solo", "task-dropped")
	if d["reason"] != "superseded by another approach" || d["from"] != store.TaskBlocked {
		t.Errorf("task-dropped event = %v", d)
	}
	tdropEvent(t, s, "solo", "task-cleaned")

	// task show reports the dropped status and reason, in text and JSON.
	r = run(t, root, nil, "task", "show", "solo")
	if r.code != ExitOK || !strings.Contains(r.stdout, "status    dropped") || !strings.Contains(r.stdout, "reason    superseded by another approach") {
		t.Errorf("task show: %+v", r)
	}
	r = run(t, root, nil, "task", "show", "solo", "--json")
	var v struct {
		Task struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		} `json:"task"`
	}
	if r.code != ExitOK || json.Unmarshal([]byte(r.stdout), &v) != nil || v.Task.Status != store.TaskDropped || v.Task.Reason != "superseded by another approach" {
		t.Errorf("task show --json: %+v (decoded %+v)", r, v)
	}
}

func TestTaskDropNeverRunPendingGoalTask(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")

	r := run(t, root, nil, "task", "drop", "g1/c", "-m", "not needed")
	if r.code != ExitOK || !strings.Contains(r.stdout, "dropped g1/c: not needed") ||
		!strings.Contains(r.stdout, "no worktree or branch to remove") || !strings.Contains(r.stdout, "Next: mill sync") {
		t.Fatalf("drop: %+v", r)
	}
	if st, _ := tdropStatus(t, root, "g1/c"); st != store.TaskDropped {
		t.Errorf("status = %s, want dropped", st)
	}
	tdropEvent(t, openTestStore(t, root), "g1/c", "task-dropped")

	// With its only dependent dropped, a dependency can be dropped too.
	if r := run(t, root, nil, "task", "drop", "g1/a", "-m", "c is gone"); r.code != ExitOK {
		t.Fatalf("drop a after c: %+v", r)
	}
}

func TestTaskDropRefusesTaskWithUnfinishedDependents(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")

	r := run(t, root, nil, "task", "drop", "g1/a", "-m", "why")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/c (pending)") || !strings.Contains(r.stderr, "drop or land them first") {
		t.Fatalf("drop: %+v", r)
	}
	if st, _ := tdropStatus(t, root, "g1/a"); st != store.TaskPending {
		t.Errorf("status = %s, want pending", st)
	}
}

func TestTaskDropRefusesOtherStatusesWithGuidance(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	br, err := openTestStore(t, root).GetBranch(context.Background(), "solo")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ status, want string }{
		{store.TaskVerified, "request changes on it or merge it instead"},
		{store.TaskRunning, "retry when it finishes"}, // refused by the claim, before DropTask
		{store.TaskLanded, "nothing to drop"},
	} {
		setStatus(t, root, "solo", c.status)
		r := run(t, root, nil, "task", "drop", "solo", "-m", "why")
		if r.code != ExitError || !strings.Contains(r.stderr, c.want) || strings.Contains(r.stdout, "dropped") {
			t.Errorf("%s: %+v, want refusal containing %q", c.status, r, c.want)
		}
		if st, _ := tdropStatus(t, root, "solo"); st != c.status {
			t.Errorf("%s: status changed to %s", c.status, st)
		}
		if _, err := os.Stat(br.Worktree); err != nil {
			t.Errorf("%s: worktree removed by a refused drop: %v", c.status, err)
		}
	}
}

func TestTaskDropWithoutReasonIsUsageError(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	for _, args := range [][]string{{"task", "drop", "solo"}, {"task", "drop", "solo", "-m", " "}, {"task", "drop", "-m", "why"}} {
		r := run(t, root, nil, args...)
		if r.code != ExitUsage || !strings.Contains(r.stderr, "mill task drop <id> -m") {
			t.Errorf("%v: %+v, want usage error", args, r)
		}
	}
	if st, _ := tdropStatus(t, root, "solo"); st != store.TaskBlocked {
		t.Errorf("status = %s, want blocked", st)
	}
}

func TestTaskDropReportsFailedWorktreeRemovalWithFinishCommand(t *testing.T) {
	t.Parallel()
	if os.Getuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	ctx := context.Background()
	br, err := openTestStore(t, root).GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	// A read-only parent directory makes removing the worktree fail.
	parent := filepath.Dir(br.Worktree)
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(parent, 0o755) })

	r := run(t, root, nil, "task", "drop", "solo", "-m", "why")
	if r.code != ExitError || !strings.Contains(r.stdout, "dropped solo: why") ||
		!strings.Contains(r.stderr, "removing worktree "+br.Worktree+" failed") ||
		!strings.Contains(r.stderr, "worktree remove --force "+br.Worktree) {
		t.Fatalf("drop: %+v", r)
	}
	if st, _ := tdropStatus(t, root, "solo"); st != store.TaskDropped {
		t.Errorf("status = %s, want dropped", st)
	}
	if !gitx.BranchExists(ctx, root, br.Name) {
		t.Errorf("branch %s deleted although its worktree is still there", br.Name)
	}
}

func TestTaskListShowsDroppedTask(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	if r := run(t, root, nil, "task", "drop", "solo", "-m", "why"); r.code != ExitOK {
		t.Fatalf("drop: %+v", r)
	}
	r := run(t, root, nil, "task", "list", "--status", "dropped")
	if r.code != ExitOK || !strings.Contains(r.stdout, "solo") || !strings.Contains(r.stdout, "dropped") || strings.Contains(r.stdout, "g1/a") {
		t.Errorf("task list --status dropped: %+v", r)
	}
	r = run(t, root, nil, "task", "list", "--status", "dropped", "--json")
	var doc struct {
		Tasks []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"tasks"`
	}
	if r.code != ExitOK || json.Unmarshal([]byte(r.stdout), &doc) != nil || len(doc.Tasks) != 1 ||
		doc.Tasks[0].ID != "solo" || doc.Tasks[0].Status != store.TaskDropped {
		t.Errorf("task list --json: %+v (decoded %+v)", r, doc)
	}
}

func TestTaskDropOfLastTaskSaysGoalIsDropped(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")

	for _, id := range []string{"g1/c", "g1/b"} {
		if r := run(t, root, nil, "task", "drop", id, "-m", "x"); r.code != ExitOK || !strings.Contains(r.stdout, "Next: mill sync") {
			t.Fatalf("drop %s: %+v", id, r)
		}
	}
	r := run(t, root, nil, "task", "drop", "g1/a", "-m", "x")
	if r.code != ExitOK || !strings.Contains(r.stdout, "goal g1 is dropped (every task was dropped)") || strings.Contains(r.stdout, "lands goal") {
		t.Fatalf("drop g1/a: %+v", r)
	}
}
