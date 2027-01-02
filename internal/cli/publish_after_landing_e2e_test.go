//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// palDep and palTask are the dependency that lands and the task published after it landed.
const (
	palDep  = "g1/p"
	palTask = "g1/c"
)

// palRun runs mill in root with an injected clock and millisecond polls and waits, and fails
// the test unless it exits 0.
func palRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	r := runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now: func() time.Time { return now }, KeepWait: wait, MergeWait: wait}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// palStatus makes the status hook report CI success, a draft PR and a mergeable one for palTask.
func palStatus(t *testing.T, h *ciPollHook) {
	t.Helper()
	draft := true
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "success", Draft: &draft,
		Mergeable: hook.MergeableYes, Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, strings.ReplaceAll(palTask, "/", "_")+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// palMarkedReady counts the marked-ready events of palTask.
func palMarkedReady(t *testing.T, s *store.Store) int {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), palTask)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == keeper.MarkedReadyEvent {
			n++
		}
	}
	return n
}

// palKeepUntil runs keeper passes of g1 (one pass per `mill keep`, with millisecond waits)
// until cond holds, and returns the output of every pass.
func palKeepUntil(t *testing.T, root, what string, cond func() bool) string {
	t.Helper()
	var out strings.Builder
	testenv.Eventually(t, what, func() bool {
		out.WriteString(palRun(t, root, "keep", "g1").stdout)
		return cond()
	})
	return out.String()
}

// palPublish runs keeper passes until palTask is published onto main after palDep landed.
func palPublish(t *testing.T, root string, s *store.Store) {
	t.Helper()
	palKeepUntil(t, root, palTask+" to be published onto main", func() bool {
		b, err := s.GetBranch(context.Background(), palTask)
		return err == nil && b.PublishedSHA != "" && b.PublishedOnto == "main"
	})
}

func TestPublishAfterLandingBuildsDependentOnTheNewBaseAndKeeperMarksItReady(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	// p is published, c waits approved in the queue for it to land.
	root, bare := rmrRepo(t, g, schedScript(map[string]string{palDep: "p.txt", palTask: "c.txt"}), "")
	s := openTestStore(t, root)
	h := ciPollConfigure(t, root, "1ms")
	palStatus(t, h)

	// p lands on the remote's base without any local fetch: the repo's origin/main is stale.
	stale := gitC(t, root, "rev-parse", "refs/remotes/origin/main")
	mergeReview(t, forge(t, bare), palDep)
	tip := remoteRefs(t, bare)["refs/heads/main"]
	if tip == stale {
		t.Fatalf("remote main = %s, want it to have moved past the stale %s", tip, stale)
	}
	if got := gitC(t, root, "rev-parse", "refs/remotes/origin/main"); got != stale {
		t.Fatalf("the repo's origin/main = %s before the run, want the stale %s", got, stale)
	}

	// The keeper finds p landed, moves c onto main and publishes it.
	palPublish(t, root, s)
	if st, reason := statusOf(t, s, palDep); st != store.TaskLanded {
		t.Fatalf("%s = %s %q, want landed", palDep, st, reason)
	}
	b, err := s.GetBranch(context.Background(), palTask)
	if err != nil {
		t.Fatal(err)
	}
	if b.PublishedOnto != "main" {
		t.Fatalf("%s published onto %q, want main", palTask, b.PublishedOnto)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/c"]; got != b.PublishedSHA {
		t.Fatalf("remote review/g1/c = %s, want the published commit %s", got, b.PublishedSHA)
	}
	if parent := gitC(t, bare, "rev-parse", b.PublishedSHA+"^"); parent != tip {
		t.Errorf("published commit's parent = %s, want the remote's new base tip %s (stale base %s)", parent, tip, stale)
	}
	if got, want := gitC(t, root, "rev-parse", b.PublishedSHA+"^{tree}"), gitC(t, root, "rev-parse", b.HeadSHA+"^{tree}"); got != want {
		t.Errorf("published tree = %s, want c's head tree %s", got, want)
	}

	// Green, draft and mergeable: the keeper marks the PR ready.
	palKeepUntil(t, root, palTask+" to be marked ready", func() bool { return palMarkedReady(t, s) > 0 })
	if st, reason := statusOf(t, s, palTask); st != store.TaskMergeable {
		t.Errorf("%s = %s %q, want mergeable", palTask, st, reason)
	}
	if n := palMarkedReady(t, s); n != 1 {
		t.Errorf("%s has %d marked-ready events, want 1", palTask, n)
	}
}

func TestPublishAfterLandingRepublishesGreenTaskWhoseHeadDiffersFromPublishedTree(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare := rmrRepo(t, g, schedScript(map[string]string{palDep: "p.txt", palTask: "c.txt"}), "")
	s := openTestStore(t, root)
	h := ciPollConfigure(t, root, "1ms")
	palStatus(t, h)
	mergeReview(t, forge(t, bare), palDep)
	palPublish(t, root, s)
	palKeepUntil(t, root, palTask+" to be marked ready", func() bool { return palMarkedReady(t, s) > 0 })
	old, err := s.GetBranch(context.Background(), palTask)
	if err != nil {
		t.Fatal(err)
	}

	// c's head moves on: its published commit no longer has the head's tree.
	if err := os.WriteFile(filepath.Join(old.Worktree, "more.txt"), []byte("more\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, old.Worktree, "add", "more.txt")
	gitC(t, old.Worktree, "commit", "-q", "-m", "more work")
	moved := old
	moved.HeadSHA, moved.GateSHA = gitC(t, old.Worktree, "rev-parse", "HEAD"), ""
	if err := s.SaveBranch(context.Background(), moved); err != nil {
		t.Fatal(err)
	}

	want := palTask + ": published tree differs from head " + strx.Short(moved.HeadSHA) + "; re-publishing"
	out := palKeepUntil(t, root, palTask+" to be re-published", func() bool {
		b, err := s.GetBranch(context.Background(), palTask)
		return err == nil && b.PublishedSHA != old.PublishedSHA
	})
	if !strings.Contains(out, want) {
		t.Errorf("keeper output lacks %q:\n%s", want, out)
	}
	b, err := s.GetBranch(context.Background(), palTask)
	if err != nil {
		t.Fatal(err)
	}
	if got, wantTree := gitC(t, root, "rev-parse", b.PublishedSHA+"^{tree}"), gitC(t, root, "rev-parse", moved.HeadSHA+"^{tree}"); got != wantTree {
		t.Errorf("re-published tree = %s, want the head's tree %s", got, wantTree)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/c"]; got != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %s, want the re-published commit %s", got, b.PublishedSHA)
	}
}
