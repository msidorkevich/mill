package publish

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// conflictHintFixture is a repo with a bare origin and a verified task "g1/a" whose commit
// adds x.txt. The caller moves origin/main so that the task conflicts with it.
func conflictHintFixture(t *testing.T, taskID string) (Options, string) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "README")
	git(t, root, "commit", "-q", "-m", "init")
	base := git(t, root, "rev-parse", "HEAD")
	bare := filepath.Join(t.TempDir(), "remote.git")
	git(t, root, "init", "-q", "--bare", bare)
	git(t, root, "remote", "add", "origin", bare)
	git(t, root, "push", "-q", "origin", "main")

	branch := "mill/" + strings.ReplaceAll(taskID, "/", "-")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, root, "worktree", "add", "-q", "-b", branch, wt, base)
	if err := os.WriteFile(filepath.Join(wt, "x.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, wt, "add", "x.txt")
	git(t, wt, "commit", "-q", "-m", "work")
	head := git(t, wt, "rev-parse", "HEAD")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	spec := taskspec.Spec{ID: taskID, Title: "Write x", Kind: "implement", Spec: "write x", Acceptance: []string{"x exists"},
		Checks: []string{"test -f x.txt"}, Size: "S"}
	if err := s.CreateTask(ctx, spec); err != nil {
		t.Fatal(err)
	}
	br := store.Branch{TaskID: taskID, Name: branch, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt}
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-verdict", "", taskID, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, taskID, store.TaskVerified)
	cfg := config.Default()
	cfg.CheckCmd = "true"
	return Options{Store: s, Cfg: cfg, Paths: paths, TaskID: taskID}, bare
}

// conflictHintMoveMain commits a conflicting x.txt on main and pushes it to origin.
func conflictHintMoveMain(t *testing.T, root string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "x.txt"), []byte("other\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", "x.txt")
	git(t, root, "commit", "-q", "-m", "other")
	git(t, root, "push", "-q", "origin", "main")
}

func TestConflictHintNamesReviewRebaseAndRunInOrder(t *testing.T) {
	t.Parallel()
	o, bare := conflictHintFixture(t, "g1/a")
	conflictHintMoveMain(t, o.Paths.Root)

	_, err := Publish(context.Background(), o)
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleConflict {
		t.Fatalf("publish error = %v, want a conflict refusal", err)
	}
	msg := err.Error()
	steps := []string{"mill review changes g1/a -m", "mill task rebase g1/a", "mill run g1"}
	last := -1
	for _, step := range steps {
		i := strings.Index(msg, step)
		if i < 0 || i <= last {
			t.Fatalf("message %q does not name %q after the previous step", msg, step)
		}
		last = i
	}
	if !strings.Contains(msg, "x.txt") || !strings.Contains(msg, "origin/main") {
		t.Errorf("message %q does not name the file and the base", msg)
	}
	if _, err := gitx.RevParse(context.Background(), bare, "refs/heads/review/g1/a"); err == nil {
		t.Error("conflicting task pushed a review branch")
	}
	if tk, _ := o.Store.GetTask(context.Background(), "g1/a"); tk.Status != store.TaskVerified {
		t.Errorf("status = %s, want verified", tk.Status)
	}
}

func TestConflictHintWithoutGoalSuggestsTaskRun(t *testing.T) {
	t.Parallel()
	o, _ := conflictHintFixture(t, "t1")
	conflictHintMoveMain(t, o.Paths.Root)

	_, err := Publish(context.Background(), o)
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleConflict {
		t.Fatalf("publish error = %v, want a conflict refusal", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "mill review changes t1 -m") || !strings.Contains(msg, "mill task rebase t1") ||
		!strings.Contains(msg, "mill task run --file <file> --retry") || strings.Contains(msg, "mill run ") {
		t.Errorf("message = %q", msg)
	}
}
