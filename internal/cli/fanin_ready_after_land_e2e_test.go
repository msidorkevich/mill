//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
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

// This test reproduces finding 323 end to end: a fan-in task is published from the queue onto the
// base while its dependencies are still published, they are merged on the remote, CI is green at
// the published commit, and the keeper must restack the fan-in and mark its PR ready instead of
// logging "published tree differs from head; re-publishing" and "nothing to push" on every pass.
// It asserts outcomes only: one marked-ready event at the published commit, the remote at that
// commit, a restacked head, no re-publish loop, and that every "published tree differs from head"
// line names the pre-restack head. It never counts how many passes logged the line.
// It runs `mill run` with watching, the fake runner, a bare remote and a scripted status hook,
// with millisecond polls.

const (
	fraDepA   = "g1/p"
	fraDepB   = "g1/q"
	fraFanIn  = "g1/c"
	fraBranch = "review/g1/c"
)

// fraSetup makes goal g1 with dependencies p and q (published) and the fan-in c on both
// (approved, queued), a bare remote and a status hook that reports CI success for every task and
// a draft, mergeable PR for the fan-in.
func fraSetup(t *testing.T) (root, bare string) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{fraDepA: "p.txt", fraDepB: "q.txt", fraFanIn: "c.txt"}), "")
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Fan-in ready after landing",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "q", file: "q.txt"},
		schedTask{id: "c", file: "c.txt", deps: []string{"p", "q"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare = addRemote(t, root)
	for _, id := range []string{fraFanIn, fraDepA, fraDepB} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	h := ciPollConfigure(t, root, "1ms")
	for _, id := range []string{fraDepA, fraDepB, fraFanIn} {
		fraStatus(t, h, id, id == fraFanIn)
	}
	return root, bare
}

// fraStatus makes the status hook report CI success and a mergeable PR for id, a draft one when
// draft is set.
func fraStatus(t *testing.T, h *ciPollHook, id string, draft bool) {
	t.Helper()
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "success", Draft: &draft,
		Mergeable: hook.MergeableYes, Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, strings.ReplaceAll(id, "/", "_")+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// fraPublishFanInBeforeLanding publishes the fan-in's own change (its file only) onto the base
// tip before the dependencies land and records it as the keeper would, while the store still has
// the dependencies published. Only then it merges both dependencies on the remote, so the
// published tree lacks the dependencies' files that the fan-in's head carries.
func fraPublishFanInBeforeLanding(t *testing.T, root, bare string, s *store.Store) string {
	t.Helper()
	ctx := context.Background()
	f := forge(t, bare)
	oldBase := gitC(t, f, "rev-parse", "origin/main")
	gitC(t, f, "checkout", "-q", "-b", "fanin", oldBase)
	forgeCommit(t, f, "c.txt", "x\n", "g1/c published before its dependencies land")
	gitC(t, f, "push", "-q", "origin", "HEAD:refs/heads/"+fraBranch)
	sha := gitC(t, f, "rev-parse", "HEAD")
	gitC(t, f, "checkout", "-q", "main")
	gitC(t, root, "fetch", "-q", "origin")
	if err := s.SetBranchPublished(ctx, fraFanIn, fraBranch, sha); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, fraFanIn, store.TaskPublished, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordTaskPublished(ctx, "g1", fraFanIn,
		store.TaskPublishedData{SHA: sha, Parent: oldBase, Remote: "origin", Ref: fraBranch, Onto: "main"}); err != nil {
		t.Fatal(err)
	}
	mergeReview(t, f, fraDepA)
	mergeReview(t, f, fraDepB)
	return sha
}

// fraHasFile reports whether commit sha in dir has the file name.
func fraHasFile(t *testing.T, dir, sha, name string) bool {
	t.Helper()
	return gitC(t, dir, "ls-tree", "--name-only", sha, name) != ""
}

// fraReadyHeads returns the published commits of the marked-ready events of the fan-in.
func fraReadyHeads(t *testing.T, s *store.Store) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), fraFanIn)
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, ev := range evs {
		if ev.Kind != keeper.MarkedReadyEvent {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		heads = append(heads, d.Head)
	}
	return heads
}

// fraIsAncestor reports whether commit anc is an ancestor of commit desc in dir.
func fraIsAncestor(t *testing.T, dir, anc, desc string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", dir, "merge-base", "--is-ancestor", anc, desc)
	err := cmd.Run()
	if err == nil {
		return true
	}
	if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
		return false
	}
	t.Fatalf("git merge-base --is-ancestor %s %s: %v", anc, desc, err)
	return false
}

func TestFanInPublishedBeforeDependencyLandsIsMarkedReady(t *testing.T) {
	t.Parallel()
	root, bare := fraSetup(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, err := s.GetBranch(ctx, fraFanIn)
	if err != nil {
		t.Fatal(err)
	}
	depA, err := s.GetBranch(ctx, fraDepA)
	if err != nil {
		t.Fatal(err)
	}
	if !fraIsAncestor(t, root, depA.HeadSHA, before.HeadSHA) {
		t.Fatalf("the head of %s does not carry %s: the scenario has no dependency merge to drop", fraFanIn, fraDepA)
	}
	published := fraPublishFanInBeforeLanding(t, root, bare, s)
	// The scenario reaches the tree-mismatch path: the published commit lacks the dependencies'
	// files that the fan-in's head carries, and the published commit is not on the landed base.
	for _, name := range []string{"p.txt", "q.txt"} {
		if fraHasFile(t, root, published, name) {
			t.Fatalf("the published commit %s has %s: it was not published before %s landed", published, name, fraDepA)
		}
		if !fraHasFile(t, root, before.HeadSHA, name) {
			t.Fatalf("the head of %s lacks %s: the published tree would not differ from head", fraFanIn, name)
		}
	}
	gitC(t, root, "fetch", "-q", "origin")
	if fraIsAncestor(t, root, "origin/main", published) {
		t.Fatalf("the published commit %s already contains the landed base", published)
	}

	runCtx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
		return Run(runCtx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			EventsPoll: groupBPoll, KeepWait: wait, MergeWait: wait,
			Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }, RunWatch: true}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		cancel()
		r.finish(t)
	})

	testenv.EventuallyUntil(t, fraFanIn+" to be marked ready", func() bool {
		return len(fraReadyHeads(t, s)) > 0
	}, r.ended())

	testenv.EventuallyUntil(t, fraFanIn+" to be restacked onto the landed base", func() bool {
		b, err := s.GetBranch(ctx, fraFanIn)
		return err == nil && b.HeadSHA != before.HeadSHA
	}, r.ended())

	b, err := s.GetBranch(ctx, fraFanIn)
	if err != nil {
		t.Fatal(err)
	}
	heads := fraReadyHeads(t, s)
	if len(heads) != 1 || heads[0] != b.PublishedSHA {
		t.Errorf("marked-ready events at %v, want exactly one at the published commit %s", heads, b.PublishedSHA)
	}
	if got := remoteRefs(t, bare)["refs/heads/"+fraBranch]; got != b.PublishedSHA {
		t.Errorf("remote %s = %s, want the published commit %s (it started at %s)", fraBranch, got, b.PublishedSHA, published)
	}
	if st, reason := statusOf(t, s, fraFanIn); st != store.TaskMergeable {
		t.Errorf("%s = %s %q, want mergeable", fraFanIn, st, reason)
	}
	// The fan-in was restacked: its head moved and no longer carries the dependency's branch.
	if b.HeadSHA == before.HeadSHA {
		t.Errorf("%s was not restacked: head still %s", fraFanIn, before.HeadSHA)
	}
	for _, dep := range []string{fraDepA, fraDepB} {
		db, err := s.GetBranch(ctx, dep)
		if err != nil {
			t.Fatal(err)
		}
		if fraIsAncestor(t, root, db.HeadSHA, b.HeadSHA) {
			t.Errorf("the head of %s still carries the head of %s (%s)", fraFanIn, dep, db.HeadSHA)
		}
	}

	out := r.stdout.String() + r.stderr.String()
	if i := strings.Index(out, "re-publishing"); i >= 0 && strings.Contains(out[i:], "nothing to push") {
		t.Errorf("the keeper log has a re-publish loop (\"re-publishing\" then \"nothing to push\"):\n%s", out)
	}
	if strings.Contains(out, "nothing to push") {
		t.Errorf("the keeper log says \"nothing to push\":\n%s", out)
	}
	// The keeper may log the mismatch on several passes (a concurrent merge watch can delay the
	// restack), but only for the head it found before the restack, never for the restacked head.
	const differs = "published tree differs from head "
	for _, line := range strings.Split(out, "\n") {
		i := strings.Index(line, differs)
		if i < 0 {
			continue
		}
		named := strings.Fields(line[i+len(differs):])
		if len(named) == 0 || strings.TrimRight(named[0], ";:,") != strx.Short(before.HeadSHA) {
			t.Errorf("the keeper log names a head other than the pre-restack head %s as differing from the published tree: %q",
				strx.Short(before.HeadSHA), line)
		}
	}
}
