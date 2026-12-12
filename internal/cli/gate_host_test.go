package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// gateHostUseTmux sets host.kind = "tmux" in the repo's config and keeps no failed windows.
func gateHostUseTmux(t *testing.T, root string) {
	t.Helper()
	p := project.PathsAt(root)
	b, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Config, append(b, []byte("[host]\nkind = \"tmux\"\nkeep_failed = \"0s\"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSyncRunsRestackGateOnConfiguredTmuxHost(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	ctx := context.Background()
	s := openTestStore(t, root)
	commitInWorktree(t, s, "g2/a", "more.txt", "m\n")
	gateHostUseTmux(t, root)
	lookPath, log := fakeTmuxPath(t, "tmux", nil)

	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil), LookPath: lookPath}, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b  onto mill/g2/a") {
		t.Fatalf("sync: %+v", r)
	}
	if calls := tmuxCalls(t, log); !strings.Contains(calls, "new-window ") {
		t.Fatalf("the sync gate did not run in a tmux window:\n%s", calls)
	}
	if tk, _ := s.GetTask(ctx, "g2/b"); tk.Status != store.TaskVerified {
		t.Errorf("g2/b status = %s", tk.Status)
	}
	if br, _ := s.GetBranch(ctx, "g2/b"); br.GateSHA != br.HeadSHA {
		t.Errorf("gate not recorded on the restacked head: %+v", br)
	}
}

func TestTaskRebaseRestoreRunsGateOnConfiguredTmuxHost(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	ctx := context.Background()
	s := openTestStore(t, root)
	// a moves with its own b.txt, so restacking b onto it conflicts.
	commitInWorktree(t, s, "g2/a", "b.txt", "a's b\n")
	before, _ := s.GetBranch(ctx, "g2/b")
	if r := run(t, root, nil, "sync"); r.code != ExitOK || !strings.Contains(r.stdout, "b.txt") {
		t.Fatalf("sync: %+v", r)
	}
	if tk, _ := s.GetTask(ctx, "g2/b"); tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskVerified ||
		!strings.Contains(tk.Reason, "b.txt") || !strings.Contains(tk.Reason, "the branch is unchanged") || !strings.Contains(tk.Reason, "mill keep") {
		t.Fatalf("g2/b = %s from %q: %q", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
	if after, _ := s.GetBranch(ctx, "g2/b"); after.HeadSHA != before.HeadSHA || gitC(t, root, "rev-parse", "mill/g2/b") != before.HeadSHA {
		t.Fatalf("the blocked restack moved g2/b: %s -> %s", before.HeadSHA, after.HeadSHA)
	}
	a, _ := s.GetBranch(ctx, "g2/a")
	// a drops its b.txt and adds a new file, so b's rebased tree is new and its gate re-runs.
	gitC(t, a.Worktree, "rm", "-q", "b.txt")
	if err := os.WriteFile(filepath.Join(a.Worktree, "more.txt"), []byte("m\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, a.Worktree, "add", "more.txt")
	gitC(t, a.Worktree, "commit", "-q", "-m", "drop b.txt, add more.txt")
	a.HeadSHA = gitC(t, a.Worktree, "rev-parse", "HEAD")
	a.GateSHA = a.HeadSHA
	if err := s.SaveBranch(ctx, a); err != nil {
		t.Fatal(err)
	}

	gateHostUseTmux(t, root)
	lookPath, log := fakeTmuxPath(t, "tmux", nil)
	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil), LookPath: lookPath}, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b is verified again") {
		t.Fatalf("rebase: %+v", r)
	}
	if calls := tmuxCalls(t, log); !strings.Contains(calls, "new-window ") {
		t.Fatalf("the restore gate did not run in a tmux window:\n%s\n%+v", calls, r)
	}
	if br, _ := s.GetBranch(ctx, "g2/b"); br.GateSHA != br.HeadSHA {
		t.Errorf("gate not recorded on the rebased head: %+v", br)
	}
}

func TestSyncFailsWhenConfiguredTmuxHostIsMissing(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "g2/b")
	commitInWorktree(t, s, "g2/a", "more.txt", "m\n")
	gateHostUseTmux(t, root)

	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil), LookPath: noTmuxPath}, "sync")
	if r.code != ExitError || !strings.Contains(r.stderr, "mill sync: host.kind = tmux needs the tmux binary") {
		t.Fatalf("sync: %+v", r)
	}
	if strings.Contains(r.stdout, "Restacked") || strings.Contains(r.stdout, "Synced") {
		t.Fatalf("sync work ran despite the host error:\n%s", r.stdout)
	}
	if after, _ := s.GetBranch(ctx, "g2/b"); after.HeadSHA != before.HeadSHA {
		t.Errorf("g2/b moved despite the host error: %s -> %s", before.HeadSHA, after.HeadSHA)
	}
}
