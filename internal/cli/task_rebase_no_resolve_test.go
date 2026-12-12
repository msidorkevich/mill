package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTaskRebaseWithoutResolverConflictReportsWithoutBlocking(t *testing.T) {
	t.Parallel()
	root, _ := rebaseResolveSoloRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, err := s.GetTask(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "task", "rebase", "--no-resolve", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "clash.txt") || !strings.Contains(r.stderr, "the branch is unchanged") {
		t.Fatalf("rebase: %+v", r)
	}
	after, err := s.GetTask(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Reason != before.Reason || after.RestackBlockedFrom != before.RestackBlockedFrom {
		t.Errorf("task = %s (%q), was %s (%q)", after.Status, after.Reason, before.Status, before.Reason)
	}
	if now, _ := s.GetBranch(ctx, "solo"); now.HeadSHA != br.HeadSHA || now.StartSHA != br.StartSHA || now.Base != br.Base {
		t.Errorf("branch row = %+v, was %+v", now, br)
	}
	if head := gitC(t, root, "rev-parse", br.Name); head != br.HeadSHA {
		t.Errorf("branch at %s, want %s", head, br.HeadSHA)
	}
}

func TestTaskRebaseWithoutResolverFailedStepNamesReasonWithoutBlocking(t *testing.T) {
	t.Parallel()
	root, _ := rebaseResolveSoloRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, err := s.GetTask(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	// A lock on the branch ref stops the squash before the rebase can conflict.
	refLock := filepath.Join(gitC(t, root, "rev-parse", "--path-format=absolute", "--git-common-dir"), "refs", "heads", br.Name+".lock")
	if err := os.WriteFile(refLock, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "task", "rebase", "--no-resolve", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "squashing the own commits") || !strings.Contains(r.stderr, "the branch is unchanged") ||
		!strings.Contains(r.stderr, "the task is not blocked") || strings.Contains(r.stderr, "conflicts in ;") || strings.Contains(r.stderr, "mill keep") {
		t.Fatalf("rebase: %+v", r)
	}
	after, err := s.GetTask(ctx, "solo")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Reason != before.Reason || after.RestackBlockedFrom != before.RestackBlockedFrom {
		t.Errorf("task = %s (%q), was %s (%q)", after.Status, after.Reason, before.Status, before.Reason)
	}
	if head := gitC(t, root, "rev-parse", br.Name); head != br.HeadSHA {
		t.Errorf("branch at %s, want %s", head, br.HeadSHA)
	}
}
