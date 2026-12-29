package claimwork

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// pfsSetup records branch main of a fresh repo at its current head for task g1/a and makes
// the worktree dirty: a changed tracked file and an untracked one. extra runs before the
// worktree is dirtied, after the head is recorded.
func pfsSetup(t *testing.T, extra func(repo string)) (repo string, s *store.Store, task store.Task, br store.Branch) {
	t.Helper()
	ctx := context.Background()
	repo = gitRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	preflightGit(t, repo, "add", "a.txt")
	preflightGit(t, repo, "commit", "-q", "-m", "add a")
	recorded := preflightGit(t, repo, "rev-parse", "HEAD")
	s = tempStore(t, "g1/a")
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "g1/a", Name: "main", Worktree: repo, StartSHA: recorded, BaseSHA: recorded, HeadSHA: recorded}); err != nil {
		t.Fatal(err)
	}
	if extra != nil {
		extra(repo)
	}
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var err error
	if task, err = s.GetTask(ctx, "g1/a"); err != nil {
		t.Fatal(err)
	}
	if br, err = s.GetBranch(ctx, "g1/a"); err != nil {
		t.Fatal(err)
	}
	return repo, s, task, br
}

// pfsSavedEvents returns the data of every worktree-saved event of task g1/a.
func pfsSavedEvents(t *testing.T, s *store.Store) []store.WorktreeSavedData {
	t.Helper()
	evs, err := s.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.WorktreeSavedData
	for _, ev := range evs {
		if ev.Kind != "worktree-saved" || ev.TaskID != "g1/a" {
			continue
		}
		var d store.WorktreeSavedData
		if err := json.Unmarshal([]byte(ev.Data), &d); err != nil {
			t.Fatalf("decode worktree-saved data %s: %v", ev.Data, err)
		}
		out = append(out, d)
	}
	return out
}

// pfsCheckSaved asserts the worktree is clean and one worktree-saved event names a patch
// under runs holding the change to a.txt.
func pfsCheckSaved(t *testing.T, repo, runs string, s *store.Store) {
	t.Helper()
	dirty, err := gitx.HasChanges(context.Background(), repo)
	if err != nil {
		t.Fatal(err)
	}
	if dirty {
		t.Errorf("worktree still has changes after Preflight:\n%s", preflightGit(t, repo, "status", "--porcelain"))
	}
	evs := pfsSavedEvents(t, s)
	if len(evs) != 1 {
		t.Fatalf("worktree-saved events = %+v, want 1", evs)
	}
	if !strings.HasPrefix(evs[0].Patch, runs) {
		t.Errorf("patch = %q, want it under %q", evs[0].Patch, runs)
	}
	patch, err := os.ReadFile(evs[0].Patch)
	if err != nil {
		t.Fatalf("read the saved patch: %v", err)
	}
	for _, want := range []string{"a.txt", "+two", "new.txt"} {
		if !strings.Contains(string(patch), want) {
			t.Errorf("patch does not contain %q:\n%s", want, patch)
		}
	}
	if !strings.Contains(evs[0].Reason, "sync found uncommitted changes before the task was restacked onto main") {
		t.Errorf("event reason = %q", evs[0].Reason)
	}
}

func TestPreflightSavesDirtyWorktreeAtRecordedHeadAndPasses(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo, s, task, br := pfsSetup(t, nil)
	runs := t.TempDir()
	var out bytes.Buffer
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync"), Out: &out, Paths: project.Paths{Runs: runs}, Who: "sync", Verb: "restacked"}

	ok, err := w.Preflight(ctx, task, br, "main")
	if err != nil || !ok {
		t.Fatalf("Preflight = %v, %v; want ok\noutput:\n%s", ok, err, out.String())
	}
	got, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status == store.TaskBlocked {
		t.Fatalf("task blocked: %s", got.Reason)
	}
	pfsCheckSaved(t, repo, runs, s)
	if patch := pfsSavedEvents(t, s)[0].Patch; !strings.Contains(out.String(), patch) {
		t.Errorf("output does not name the patch %s:\n%s", patch, out.String())
	}
}

func TestPreflightSavesDirtyWorktreeThenBlocksHandAddedCommit(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	var added string
	repo, s, task, br := pfsSetup(t, func(repo string) {
		preflightGit(t, repo, "commit", "-q", "--allow-empty", "-m", "fix typo by hand")
		added = preflightGit(t, repo, "rev-parse", "HEAD")
	})
	runs := t.TempDir()
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync"), Paths: project.Paths{Runs: runs}, Who: "sync", Verb: "restacked"}

	ok, err := w.Preflight(ctx, task, br, "main")
	if err != nil || ok {
		t.Fatalf("Preflight = %v, %v; want a block", ok, err)
	}
	pfsCheckSaved(t, repo, runs, s)
	got, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TaskBlocked {
		t.Fatalf("status = %s, want blocked", got.Status)
	}
	for _, want := range []string{"probably added by hand", strx.Short(added) + ` "fix typo by hand"`} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason = %q\nwant it to contain %q", got.Reason, want)
		}
	}
	if strings.Contains(got.Reason, "uncommitted changes") {
		t.Errorf("reason = %q still blames uncommitted changes", got.Reason)
	}
}

func TestPreflightWithoutRunsDirectoryBlocksDirtyWorktree(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo, s, task, br := pfsSetup(t, nil)
	w := &Worker{Store: s, Claimer: store.NewClaimer("sync"), Who: "sync", Verb: "restacked"}

	ok, err := w.Preflight(ctx, task, br, "main")
	if err != nil || ok {
		t.Fatalf("Preflight = %v, %v; want a block", ok, err)
	}
	got, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TaskBlocked {
		t.Fatalf("status = %s, want blocked", got.Status)
	}
	for _, want := range []string{"has uncommitted changes", "mill has no runs directory to save them to"} {
		if !strings.Contains(got.Reason, want) {
			t.Errorf("reason = %q\nwant it to contain %q", got.Reason, want)
		}
	}
	if dirty, err := gitx.HasChanges(ctx, repo); err != nil || !dirty {
		t.Errorf("HasChanges = %v, %v; want the changes left in place", dirty, err)
	}
	if evs := pfsSavedEvents(t, s); len(evs) != 0 {
		t.Errorf("worktree-saved events = %+v, want none", evs)
	}
}
