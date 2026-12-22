package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// republishCauseRetry re-publishes the publish-blocked task solo of root with
// republishBlocked, whose publish builds its tree with build, and returns the task after it.
func republishCauseRetry(t *testing.T, root string, s *store.Store, build func(ctx context.Context, dir, start, head, parent string) (string, []string, error)) store.Task {
	t.Helper()
	ctx := context.Background()
	paths, cfg, ps, err := openProject(ctx, Env{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	var out, errb strings.Builder
	env := Env{Dir: root, Stdout: &out, Stderr: &errb}
	rv, err := newMoveResolver(env, "run", paths, cfg, ps, env.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(publish.SetTreeBuilder(build))
	if err := republishBlocked(ctx, env, ps, cfg, paths, store.NewClaimer("run"), rv, rpbTask(t, s, "solo")); err == nil {
		t.Fatalf("republish succeeded:\n%s%s", out.String(), errb.String())
	}
	tk := rpbTask(t, s, "solo")
	if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || !tk.Approved {
		t.Fatalf("solo = %s, approved %v, mark %d: %q; want publish-blocked", tk.Status, tk.Approved, tk.PublishBlocked, tk.Reason)
	}
	return tk
}

// Serial: replaces the process-wide tree builder (publish.SetTreeBuilder).
func TestRepublishBlockedRecordsBaseMovedWhenRefusedForOwnPaths(t *testing.T) {
	root, _, s := rpbSolo(t)
	tk := republishCauseRetry(t, root, s, extraPathBuilder("extra.txt"))
	if tk.PublishBlockCause != store.PublishBlockBaseMoved {
		t.Errorf("cause = %q, want %q; reason %q", tk.PublishBlockCause, store.PublishBlockBaseMoved, tk.Reason)
	}
	if !strings.Contains(tk.Reason, "extra.txt") {
		t.Errorf("reason does not name the extra path: %q", tk.Reason)
	}
}

// Serial: replaces the process-wide tree builder (publish.SetTreeBuilder).
func TestRepublishBlockedClearsTheCauseOnAnotherPublishFailure(t *testing.T) {
	root, _, s := rpbSolo(t)
	// The block starts as base-moved: another failure must not keep that cause.
	tk := rpbTask(t, s, "solo")
	if err := s.BlockPublishCause(context.Background(), "solo", tk.PublishBlocked, "old publish failure", store.PublishBlockBaseMoved); err != nil {
		t.Fatal(err)
	}
	tk = republishCauseRetry(t, root, s, func(context.Context, string, string, string, string) (string, []string, error) {
		return "", nil, errors.New("tree builder broke")
	})
	if tk.PublishBlockCause != "" {
		t.Errorf("cause = %q, want empty; reason %q", tk.PublishBlockCause, tk.Reason)
	}
	if !strings.Contains(tk.Reason, "tree builder broke") {
		t.Errorf("reason does not say why the publish failed: %q", tk.Reason)
	}
}
