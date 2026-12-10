package keeper

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// mergeDuringFixEnv is a keeper env whose published task g1/a conflicts with main (resolved
// by rerere) and whose gate fails after the restack, so the fixer runs. The fixer merges the
// published commit into main on the remote while it runs when merge is set. The publish and
// update hooks leave a marker file once the task is published.
type mergeDuringFixEnv struct {
	*env
	pub     string // the published commit of g1/a
	updated string // written by the publish and update hooks after the first publish
}

func mergeDuringFixSetup(t *testing.T, merge bool) *mergeDuringFixEnv {
	t.Helper()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git not installed")
	}
	impl := implStep(map[string]string{"shared.txt": resolved + "fixed\n"})
	script := runner.Script{
		runner.RoleImplementer: {impl},
		runner.RoleVerifier:    {verdictStep("pass")},
	}
	e := &mergeDuringFixEnv{env: setup(t, "grep -q fixed shared.txt", script)}
	ctx := context.Background()
	e.o.Cfg.OnPublish = "echo https://example.test/pr/1"
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	e.pub = pr.SHA
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	e.updated = filepath.Join(t.TempDir(), "updated")
	hookCmd := "touch '" + e.updated + "' && echo https://example.test/pr/1"
	e.o.Cfg.OnPublish, e.o.Cfg.OnUpdate = hookCmd, hookCmd
	if merge {
		// The review's merge commit waits on the remote, off main, until the fixer runs.
		mergeCommit := git(t, e.root, "commit-tree", tip+"^{tree}", "-p", tip, "-p", e.pub, "-m", "merge review")
		git(t, e.root, "push", "-q", "origin", mergeCommit+":refs/heads/merge-pending")
		impl.Shell = "'" + gitBin + "' --git-dir='" + e.bare + "' update-ref refs/heads/main " + mergeCommit
		e.fake = runner.NewFake(runner.Script{
			runner.RoleImplementer: {impl},
			runner.RoleVerifier:    {verdictStep("pass")},
		})
		e.o.Pipeline.Runner = e.fake
	}
	return e
}

func mergeDuringFixTask(t *testing.T, s *store.Store) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestMergeDuringFixerIsDetectedAsLanded(t *testing.T) {
	t.Parallel()
	e := mergeDuringFixSetup(t, true)

	res := e.pass(t)
	if e.roleCalls(runner.RoleImplementer) != 1 {
		t.Fatalf("fixer runs = %d, want 1\n%s", e.roleCalls(runner.RoleImplementer), e.out)
	}
	if !mergeRecheckLanded(res, taskID) {
		t.Fatalf("landed = %+v, want %s\n%s", res.Sync.Landed, taskID, e.out)
	}
	tk := mergeDuringFixTask(t, e.o.Store)
	if tk.Status != store.TaskLanded || tk.ReturnStatus != "" {
		t.Fatalf("task = %s (return_status %q, %s), want landed", tk.Status, tk.ReturnStatus, tk.Reason)
	}
	if len(res.Republished) != 0 || len(res.NeedsRepublish) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want no re-publish\n%s", res, e.out)
	}
	if _, err := os.Stat(e.updated); !os.IsNotExist(err) {
		t.Fatalf("a publish or update hook ran (stat err %v)\n%s", err, e.out)
	}
	// Landing may clean the review branch up; it is never moved to a new commit.
	if ref := git(t, e.bare, "for-each-ref", "--format=%(objectname)", "refs/heads/"+publish.ReviewRef(taskID)); ref != "" && ref != e.pub {
		t.Fatalf("review branch = %s, want %s or deleted", ref, e.pub)
	}
}

// Without a merge during the fixer, the fixed published task is re-published as before.
func TestMergeDuringFixAbsentRepublishesFixedTask(t *testing.T) {
	t.Parallel()
	e := mergeDuringFixSetup(t, false)

	res := e.pass(t)
	if len(res.Fixed) != 1 || len(res.Republished) != 1 || mergeRecheckLanded(res, taskID) {
		t.Fatalf("result = %+v; want the task fixed and re-published\n%s", res, e.out)
	}
	if tk := mergeDuringFixTask(t, e.o.Store); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
	if _, err := os.Stat(e.updated); err != nil {
		t.Fatalf("no publish or update hook ran: %v\n%s", err, e.out)
	}
}
