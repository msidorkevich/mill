package keeper

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// TestRepublishLandsMergedTaskInsteadOfGating covers the keeper's re-publish of a published
// task (unblock, fan-in) whose review merged since the pass's sync: it is landed, with no gate
// run, no push and no update hook.
func TestRepublishLandsMergedTaskInsteadOfGating(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "gated")
	e.o.Cfg.CheckCmd = "touch '" + marker + "'"
	hook := filepath.Join(t.TempDir(), "hook")
	e.o.Cfg.OnUpdate = "touch '" + hook + "'"
	e.o.MergeRecheckInterval = -1
	e.ksmPublish(t, taskID)
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	before := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))

	// It has new work to re-publish, but its published commit merged first.
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "more.txt", "more\n", "more work")
	br.HeadSHA, br.GateSHA = head, ""
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")

	o := e.o
	o.Claimer = store.NewClaimer("keep")
	if err := e.o.Store.ClaimTasks(ctx, o.Claimer, []string{taskID}); err != nil {
		t.Fatal(err)
	}
	res := &Result{}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res}
	if err := k.republish(ctx, taskID); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}
	if tk, _ := e.o.Store.GetTask(ctx, taskID); tk.Status != store.TaskLanded {
		t.Errorf("status = %s (%q), want landed\n%s", tk.Status, tk.Reason, e.out)
	}
	if len(res.Sync.Landed) != 1 || res.Sync.Landed[0].TaskID != taskID {
		t.Errorf("landed = %+v, want %s", res.Sync.Landed, taskID)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Errorf("the gate ran for a merged task")
	}
	if _, err := os.Stat(hook); err == nil {
		t.Errorf("the update hook ran for a merged task")
	}
	if after := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); after != before {
		t.Errorf("review ref moved from %s to %s, want no push", before, after)
	}
	if len(res.Republished) != 0 {
		t.Errorf("republished = %+v, want none", res.Republished)
	}
}
