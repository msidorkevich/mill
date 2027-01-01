package approvalq

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

type env struct {
	s      *store.Store
	cfg    config.Config
	paths  project.Paths
	root   string
	bare   string
	goal   string
	marker string // the check command creates it when it runs
	out    *bytes.Buffer
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeCommit(t *testing.T, dir, name, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

// approvalqTmpl is the repository setup starts from: work repository root on main with one
// commit, pushed to the bare remote.git that is its origin.
var approvalqTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "base.txt"), []byte("base\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", ".gitignore"},
		{"add", "base.txt"},
		{"commit", "-q", "-m", "init"},
		{"init", "-q", "--bare", bare},
		{"remote", "add", "origin", bare},
		{"push", "-q", "origin", "main"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

// setup creates a repo with a bare remote and a goal with task a and task b stacked on a, both
// verified at attempt 1 with a green gate and no approval. publishMode is the publish key.
func setup(t *testing.T, publishMode string) *env {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	repos := approvalqTmpl.Copy(t)
	root, bare := filepath.Join(repos, "root"), filepath.Join(repos, "remote.git")
	base := git(t, root, "rev-parse", "HEAD")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "queue", Tasks: []taskspec.Spec{
		{ID: "a", Title: "Task a", Kind: "implement", Spec: "add a", Acceptance: []string{"a exists"}, Owns: []string{"a.txt"}, Size: "S"},
		{ID: "b", Title: "Task b", Kind: "implement", Spec: "add b", Acceptance: []string{"b exists"}, Owns: []string{"b.txt"}, Size: "S",
			DependsOn: []string{"a"}},
	}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "queue", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}

	e := &env{s: s, paths: paths, root: root, bare: bare, goal: g.ID, out: &bytes.Buffer{},
		marker: filepath.Join(t.TempDir(), "check-ran")}
	headA := e.addTask(t, "a", "main", base, base, "a.txt")
	e.addTask(t, "b", "mill/"+e.id("a"), base, headA, "b.txt")

	cfg := config.Default()
	cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	cfg.CheckCmd = "touch " + e.marker
	cfg.Publish = publishMode
	cfg.WorktreeRoot = t.TempDir()
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	// The gate must succeed: it gets as long as the test binary, so no loaded machine reaches
	// its timeout.
	cfg.GateTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	cfg.Budget.Task = budget.Limits{}
	cfg.GateCheckBase = false
	e.cfg = cfg
	return e
}

func (e *env) id(local string) string { return store.TaskID(e.goal, local) }

// addTask gives task local a worktree branch off from with one commit adding file, a
// finished attempt 1, a pass verdict and the verified status. It returns the branch head.
func (e *env) addTask(t *testing.T, local, baseName, baseSHA, from, file string) string {
	t.Helper()
	ctx := context.Background()
	id := e.id(local)
	wt := filepath.Join(t.TempDir(), local)
	name := "mill/" + id
	git(t, e.root, "worktree", "add", "-q", "-b", name, wt, from)
	head := writeCommit(t, wt, file, local+"\n", "work on "+local)
	if err := e.s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: baseName, BaseSHA: baseSHA, StartSHA: from,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	e.finishAttempt(t, id, 1, "implementer", head)
	storetest.SetStatus(t, e.s, id, store.TaskVerified)
	return head
}

func (e *env) finishAttempt(t *testing.T, id string, n int, role, head string) {
	t.Helper()
	ctx := context.Background()
	aid, err := e.s.StartAttempt(ctx, id, n, role)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinishAttempt(ctx, aid, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.AppendEvent(ctx, "task-verdict", e.goal, id, map[string]any{"attempt": n, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
}

func (e *env) drain(t *testing.T, ids ...string) Result {
	t.Helper()
	w := &claimwork.Worker{Store: e.s, Claimer: store.NewClaimer("test"), Out: e.out, Cfg: e.cfg, Paths: e.paths,
		Host: host.NewExec(), Who: "test", Verb: "rebased"}
	res, err := Drain(context.Background(), Options{Store: e.s, Cfg: e.cfg, Worker: w, Goal: e.goal, TaskIDs: ids, Out: e.out})
	if err != nil {
		t.Fatalf("Drain: %v\nlog:\n%s", err, e.out)
	}
	return res
}

func (e *env) task(t *testing.T, local string) store.Task {
	t.Helper()
	tk, err := e.s.GetTask(context.Background(), e.id(local))
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestDrainAutoApprovesAndPublishesVerifiedTask(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	a := e.id("a")
	res := e.drain(t, a)
	if len(res.Published) != 1 || res.Published[0].TaskID != a || res.Published[0].Ref != "review/"+a {
		t.Fatalf("published = %+v\nlog:\n%s", res.Published, e.out)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+a); got != res.Published[0].SHA {
		t.Errorf("remote review branch at %s, result says %s", got, res.Published[0].SHA)
	}
	tk := e.task(t, "a")
	if tk.Status != store.TaskPublished {
		t.Errorf("status = %s, want published", tk.Status)
	}
	if tk.ApprovedAttempt != 1 {
		t.Errorf("approved attempt = %d, want 1", tk.ApprovedAttempt)
	}
}

func TestDrainAutoQueuesChildOfUnpublishedParent(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	a, b := e.id("a"), e.id("b")
	// a is verified and out of scope: it is not published, so b must wait for it.
	res := e.drain(t, b)
	if len(res.Published) != 0 {
		t.Fatalf("published = %+v, want none", res.Published)
	}
	if len(res.Waiting) != 1 || res.Waiting[0].TaskID != b {
		t.Fatalf("waiting = %+v\nlog:\n%s", res.Waiting, e.out)
	}
	if want := "publishes when " + a + " is published"; res.Waiting[0].Reason != want {
		t.Errorf("reason = %q, want %q", res.Waiting[0].Reason, want)
	}
	tk := e.task(t, "b")
	if tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt != 1 {
		t.Errorf("b = status %s approved %v attempt %d, want verified, approved at 1", tk.Status, tk.Approved, tk.ApprovedAttempt)
	}
}

func TestDrainAutoPublishesParentBeforeChild(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	res := e.drain(t)
	if len(res.Published) != 2 || res.Published[0].TaskID != e.id("a") || res.Published[1].TaskID != e.id("b") {
		t.Fatalf("published = %+v\nwaiting = %+v\nlog:\n%s", res.Published, res.Waiting, e.out)
	}
}

func TestDrainManualLeavesUnapprovedTaskAndClearsStaleApproval(t *testing.T) {
	t.Parallel()
	e := setup(t, "manual")
	ctx := context.Background()
	b := e.id("b")
	if err := e.s.ApproveTask(ctx, b, 1); err != nil {
		t.Fatal(err)
	}
	br, err := e.s.GetBranch(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	// A verifier attempt keeps the approval, but it is no longer of the latest attempt.
	e.finishAttempt(t, b, 2, "verifier", br.HeadSHA)
	res := e.drain(t)
	if len(res.Published) != 0 || len(res.Waiting) != 0 {
		t.Fatalf("result = %+v, want nothing done\nlog:\n%s", res, e.out)
	}
	if a := e.task(t, "a"); a.Approved || a.Status != store.TaskVerified {
		t.Errorf("a = status %s approved %v, want verified and unapproved", a.Status, a.Approved)
	}
	if tb := e.task(t, "b"); tb.Approved || tb.Status != store.TaskVerified {
		t.Errorf("b = status %s approved %v, want verified with the stale approval cleared", tb.Status, tb.Approved)
	}
	if !strings.Contains(e.out.String(), "approval cleared") {
		t.Errorf("log does not report the cleared approval:\n%s", e.out)
	}
}

func TestDrainAutoReplacesApprovalOfOlderAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	ctx := context.Background()
	a := e.id("a")
	if err := e.s.ApproveTask(ctx, a, 1); err != nil {
		t.Fatal(err)
	}
	br, err := e.s.GetBranch(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	// A verifier attempt keeps the approval, but it is no longer of the latest attempt.
	e.finishAttempt(t, a, 2, "verifier", br.HeadSHA)
	res := e.drain(t, a)
	if len(res.Published) != 1 || res.Published[0].TaskID != a {
		t.Fatalf("published = %+v\nlog:\n%s", res.Published, e.out)
	}
	tk := e.task(t, "a")
	if tk.Status != store.TaskPublished || tk.ApprovedAttempt != 2 {
		t.Errorf("a = status %s approved attempt %d, want published at attempt 2", tk.Status, tk.ApprovedAttempt)
	}
	if !strings.Contains(e.out.String(), "approval of attempt 1 replaced by one of attempt 2") {
		t.Errorf("log does not report the replaced approval:\n%s", e.out)
	}
}

func TestDrainBlocksTaskOnNonDependencyPublishFailure(t *testing.T) {
	t.Parallel()
	e := setup(t, "manual")
	ctx := context.Background()
	a := e.id("a")
	if err := e.s.ApproveTask(ctx, a, 1); err != nil {
		t.Fatal(err)
	}
	// The remote is gone from git: the publish fails, not for a dependency.
	git(t, e.root, "remote", "remove", "origin")
	res := e.drain(t, a)
	if len(res.Published) != 0 || len(res.Waiting) != 0 {
		t.Fatalf("result = %+v, want nothing published or waiting", res)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "publishing the approved task failed") {
		t.Errorf("a = status %s reason %q, want blocked by the publish failure", tk.Status, tk.Reason)
	}
}

func TestDrainAutoWithoutRemoteApprovesButKeepsQueued(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	e.cfg.Remote = ""
	a := e.id("a")
	res := e.drain(t, a)
	if len(res.Published) != 0 || len(res.Waiting) != 0 {
		t.Fatalf("result = %+v, want nothing published", res)
	}
	tk := e.task(t, "a")
	if tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt != 1 {
		t.Errorf("a = status %s approved %v attempt %d, want verified and approved at 1", tk.Status, tk.Approved, tk.ApprovedAttempt)
	}
	if n := strings.Count(e.out.String(), "stays queued until a remote is set"); n != 1 {
		t.Errorf("log has %d lines about the missing remote, want 1:\n%s", n, e.out)
	}
}

func TestDrainRunsNoCombinedCheck(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	res := e.drain(t)
	if len(res.Published) != 2 {
		t.Fatalf("published = %+v\nlog:\n%s", res.Published, e.out)
	}
	if _, err := os.Stat(e.marker); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the check command ran during Drain (marker %s: %v)", e.marker, err)
	}
}

const ruleParent = "dependencies must be published or landed"

func TestWaitingReasonNamesWhatTheTaskWaitsFor(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"parent must land", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which is published; it publishes once g/a has landed"},
			"publishes when g/a lands; run `mill sync` after merging it"},
		{"parent unpublished", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which is verified; publish it first with `mill review approve g/a`"},
			"publishes when g/a is published"},
		{"parent has unpublished changes", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublishChanges, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which has changes at 1234567 that are not published (published 7654321); publish the parent first with `mill review approve g/a`"},
			"publishes when g/a publishes its new changes"},
		{"restack", &publish.RefusedError{Rule: ruleParent, Parent: "g/a", Restack: true,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, but its branch mill/g/b does not hold the parent's head 1234567 (the parent moved since); run `mill sync` or `mill keep` so it is restacked"},
			"publishes after `mill sync` or `mill keep` restacks it onto g/a"},
		{"landed parent, branch on parent", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"},
			Msg:  "task g/b is stacked on g/a, which has landed, but its branch is still based on mill/g/a; run `mill sync` to move it onto main first"},
			"publishes when `mill sync` moves it onto main"},
		{"fan-in", &publish.RefusedError{Rule: ruleParent,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a", "g/b"}},
			Msg:  "fan-in task g/d is stacked on g/c; every other dependency must have landed first, but g/a is published, g/b is verified"},
			"publishes when g/a, g/b land; run `mill sync` after merging them"},
		{"fan-in with one dependency not landed", &publish.RefusedError{Rule: ruleParent,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a"}},
			Msg:  "fan-in task g/d is stacked on g/c; every other dependency must have landed first, but g/a is published"},
			"publishes when g/a lands; run `mill sync` after merging it"},
		{"wrapped", fmt.Errorf("publish: %w", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which is running; publish it first with `mill review approve g/a`"}),
			"publishes when g/a is published"},
		{"not a refusal", errors.New("boom"), "publishes when its dependencies are published or landed"},
	}
	for _, c := range cases {
		if got := WaitingReason(c.err); got != c.want {
			t.Errorf("%s: WaitingReason = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestWaitingReasonOfRealRefusalsNamesParent checks the reasons against the refusals Publish returns.
func TestWaitingReasonOfRealRefusalsNamesParent(t *testing.T) {
	t.Parallel()
	e := setup(t, "manual")
	po := publish.Options{Store: e.s, Cfg: e.cfg, Paths: e.paths, Host: host.NewExec(), TaskID: e.id("b")}
	_, err := publish.Publish(context.Background(), po)
	if _, ok := publish.ParentRefusal(err); !ok {
		t.Fatalf("publish of b: %v, want a dependency refusal", err)
	}
	if got, want := WaitingReason(err), "publishes when "+e.id("a")+" is published"; got != want {
		t.Errorf("WaitingReason = %q, want %q", got, want)
	}
}

func TestQueuedPublishSkipsAlreadyPublishedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	t.Run("published by another process", func(t *testing.T) {
		t.Parallel()
		e := setup(t, "manual")
		a := e.id("a")
		if err := e.s.ApproveTask(ctx, a, 1); err != nil {
			t.Fatal(err)
		}
		// Another watcher published it since: its branch holds the head as published.
		br, err := e.s.GetBranch(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		if err := e.s.SetBranchPublished(ctx, a, "review/"+a, br.HeadSHA); err != nil {
			t.Fatal(err)
		}
		res := e.drain(t, a)
		if len(res.Published) != 0 || len(res.Waiting) != 0 {
			t.Fatalf("result = %+v, want nothing done\nlog:\n%s", res, e.out)
		}
		if _, err := os.Stat(e.marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the gate ran (marker: %v), want no gate", err)
		}
		if _, err := gitx.Run(ctx, e.bare, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+a); err == nil {
			t.Errorf("review/%s was pushed, want no push", a)
		}
		if tk := e.task(t, "a"); tk.Status != store.TaskPublished || tk.Reason != "" {
			t.Errorf("a = %s (%q), want published again and not blocked", tk.Status, tk.Reason)
		}
		if got, err := e.s.GetBranch(ctx, a); err != nil || got.PublishedSHA != br.HeadSHA {
			t.Errorf("branch = %+v, %v; want the published commit kept", got, err)
		}
	})
	t.Run("no longer verified", func(t *testing.T) {
		t.Parallel()
		e := setup(t, "manual")
		a := e.id("a")
		if err := e.s.ApproveTask(ctx, a, 1); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, e.s, a, store.TaskPublished)
		res := e.drain(t, a)
		if len(res.Published) != 0 {
			t.Fatalf("published = %+v, want none", res.Published)
		}
		if _, err := os.Stat(e.marker); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the gate ran (marker: %v), want no gate", err)
		}
	})
}

func TestDrainUnderHeldClaimKeepsIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "auto")
	a := e.id("a")
	// The scheduler holds a's claim after running it; its auto-publish drains under the same
	// claimer and must not release the claim between approving and publishing.
	c := store.NewClaimer("run")
	if err := e.s.ClaimTasks(ctx, c, []string{a}); err != nil {
		t.Fatal(err)
	}
	w := &claimwork.Worker{Store: e.s, Claimer: c, Out: e.out, Cfg: e.cfg, Paths: e.paths,
		Host: host.NewExec(), Who: "run", Verb: "rebased"}
	res, err := Drain(ctx, Options{Store: e.s, Cfg: e.cfg, Worker: w, Goal: e.goal, TaskIDs: []string{a}, Out: e.out})
	if err != nil || len(res.Published) != 1 {
		t.Fatalf("Drain = %+v, %v\nlog:\n%s", res, err, e.out)
	}
	if held, err := e.s.HoldsClaim(ctx, c, a); err != nil || !held {
		t.Errorf("claim held after the drain = %v, %v; want still held by the scheduler", held, err)
	}
}

// awrWaitingEvents returns the reasons of task id's task-approval-waiting events.
func awrWaitingEvents(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind != "task-approval-waiting" {
			continue
		}
		var d store.TaskApprovalWaitingData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d.Reason)
	}
	return out
}

func TestApprovalWaitingQueueRecordsReasonOnce(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	ctx := context.Background()
	a, b := e.id("a"), e.id("b")
	want := "publishes when " + a + " is published"
	// a is out of scope and stays unpublished: b waits on it in both passes.
	for pass := 1; pass <= 2; pass++ {
		res := e.drain(t, b)
		if len(res.Waiting) != 1 || res.Waiting[0].Reason != want {
			t.Fatalf("pass %d: waiting = %+v, want b waiting with %q\nlog:\n%s", pass, res.Waiting, want, e.out)
		}
	}
	if got := awrWaitingEvents(t, e.s, b); len(got) != 1 || got[0] != want {
		t.Fatalf("task-approval-waiting reasons after two passes = %q, want exactly [%q]", got, want)
	}
	if got, err := e.s.ApprovalWaitingReason(ctx, b); err != nil || got != want {
		t.Fatalf("ApprovalWaitingReason = %q, %v; want %q", got, err, want)
	}

	// Once a is published alone, b's reason no longer names it.
	if res := e.drain(t, a); len(res.Published) != 1 {
		t.Fatalf("published = %+v\nlog:\n%s", res.Published, e.out)
	}
	if got, err := e.s.ApprovalWaitingReason(ctx, b); err != nil || !strings.HasPrefix(got, "publishes") || strings.Contains(got, a) {
		t.Errorf("ApprovalWaitingReason after a published = %q, %v; want a derived one", got, err)
	}

	res := e.drain(t)
	if len(res.Published) != 1 || res.Published[0].TaskID != b {
		t.Fatalf("published = %+v\nlog:\n%s", res.Published, e.out)
	}
	if got, err := e.s.ApprovalWaitingReason(ctx, b); err != nil || got != "" {
		t.Errorf("ApprovalWaitingReason after b published = %q, %v; want empty", got, err)
	}
}

func TestApprovalWaitingQueueRecordsTypedWait(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		aStatus string
		want    func(a string) store.Wait
	}{
		{"unpublished parent", store.TaskVerified, func(a string) store.Wait {
			return store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{a}}
		}},
		{"move onto the base", store.TaskLanded, func(string) store.Wait {
			return store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "auto")
			b, want := e.id("b"), tc.want(e.id("a"))
			storetest.SetStatus(t, e.s, e.id("a"), tc.aStatus)
			res := e.drain(t, b)
			if len(res.Waiting) != 1 || !res.Waiting[0].Wait.Equal(want) || res.Waiting[0].Reason != want.Text() {
				t.Fatalf("waiting = %+v, want b with %+v\nlog:\n%s", res.Waiting, want, e.out)
			}
			evs, err := e.s.TaskEvents(ctx, b)
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, ev := range evs {
				if ev.Kind != "task-approval-waiting" {
					continue
				}
				n++
				var d store.TaskApprovalWaitingData
				if err := json.Unmarshal(ev.Data, &d); err != nil {
					t.Fatal(err)
				}
				if d.Wait == nil || !d.Wait.Equal(want) || d.Reason != want.Text() || !slices.Equal(d.WaitsFor, want.Tasks) || d.Attempt != 1 {
					t.Errorf("event = %s, want the wait %+v of attempt 1", ev.Data, want)
				}
			}
			if n != 1 {
				t.Errorf("%d task-approval-waiting events, want 1", n)
			}
		})
	}
}

// The message alone decides nothing: a refusal without a wait has the general reason.
func TestWaitingReasonOfRefusalWithoutWaitIsGeneral(t *testing.T) {
	t.Parallel()
	for _, err := range []error{
		&publish.RefusedError{Rule: ruleParent, Parent: "g/a", Msg: "task g/b is stacked on g/a, which is verified; publish it first with `x`"},
		&publish.RefusedError{Rule: ruleParent, Parent: "g/a", Msg: "its branch is still based on mill/g/a; run `mill sync` to move it onto main first"},
		&publish.RefusedError{Rule: ruleParent, Msg: "every other dependency must have landed first, but g/b is verified"},
		errors.New("boom"),
		nil,
	} {
		if got, want := WaitingReason(err), "publishes when its dependencies are published or landed"; got != want {
			t.Errorf("WaitingReason(%v) = %q, want %q", err, got, want)
		}
		if got := WaitsFor(err); len(got) != 0 {
			t.Errorf("WaitsFor(%v) = %q, want none", err, got)
		}
		if got, ok := NeedsMove(err); ok || got != "" {
			t.Errorf("NeedsMove(%v) = %q, %v; want none", err, got, ok)
		}
	}
}

func TestWaitsForListsTasksTheWaitingReasonNames(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  *publish.RefusedError
		want string
	}{
		{&publish.RefusedError{Parent: "g/p", Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g/p"}}, Msg: "task g/c is stacked on g/p, which is verified; publish it first with `x`"}, "g/p"},
		{&publish.RefusedError{Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/b", "g/d"}}, Msg: "every other dependency must have landed first, but g/b is verified, g/d is published"}, "g/b g/d"},
		// "publishes when `mill sync` moves it onto main" names no task.
		{&publish.RefusedError{Parent: "g/p", Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"}, Msg: "its branch is still based on mill/g/p; run `mill sync` to move it onto main first"}, ""},
	} {
		if got := strings.Join(WaitsFor(c.err), " "); got != c.want {
			t.Errorf("WaitsFor(%q) = %q, want %q", c.err.Msg, got, c.want)
		}
	}
}

// A second drain of this process, as the merge check's keeper pass next to the scheduler's
// auto-publish, runs while the first one is publishing b: the claim keeps it out, so b is
// published once and not blocked.
func TestRivalDrainDuringPublishLeavesClaimedTaskAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "auto")
	a, b := e.id("a"), e.id("b")
	if res := e.drain(t, a); len(res.Published) != 1 {
		t.Fatalf("published = %+v, want a\nlog:\n%s", res.Published, e.out)
	}

	drain := func(out *bytes.Buffer, role string, detect func(context.Context, string) (string, string, error)) (Result, error) {
		w := &claimwork.Worker{Store: e.s, Claimer: store.NewClaimer(role), Out: out, Cfg: e.cfg, Paths: e.paths,
			Host: host.NewExec(), Who: "test", Verb: "rebased", DetectLanding: detect}
		if detect != nil {
			// The publish checks the parent only when it could land it.
			w.LandParent = func(context.Context, string) (bool, error) { return false, errors.New("a has not landed") }
		}
		return Drain(ctx, Options{Store: e.s, Cfg: e.cfg, Worker: w, Goal: e.goal, TaskIDs: []string{b}, Out: out})
	}
	var rivalOut, out bytes.Buffer
	var rival Result
	var rivalErr error
	rivals := 0
	// The publish of b looks whether its parent landed: the rival drains at that moment.
	res, err := drain(&out, "run", func(context.Context, string) (string, string, error) {
		if rivals++; rivals == 1 {
			rival, rivalErr = drain(&rivalOut, "run-sync", nil)
		}
		return "", "", nil
	})
	if err != nil {
		t.Fatalf("Drain: %v\nlog:\n%s", err, &out)
	}
	if rivals == 0 {
		t.Fatalf("the rival never ran during the publish\nlog:\n%s", &out)
	}
	if rivalErr != nil || len(rival.Published) != 0 || !strings.Contains(rivalOut.String(), b+": busy (claimed by mill ") {
		t.Errorf("rival drain = %+v, %v; want b left alone as busy\nlog:\n%s", rival, rivalErr, &rivalOut)
	}
	if len(res.Published) != 1 || res.Published[0].TaskID != b {
		t.Errorf("published = %+v, want b\nlog:\n%s", res.Published, &out)
	}
	if tk := e.task(t, "b"); tk.Status != store.TaskPublished {
		t.Errorf("b = %s (%q), want published", tk.Status, tk.Reason)
	}
}
