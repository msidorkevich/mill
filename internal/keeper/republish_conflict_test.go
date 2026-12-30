package keeper

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

// krcSetup publishes g1/a, then moves main on the line the task changes and gives the task a
// further commit, so that its re-publish has something to push and is refused for conflicting
// with the base. It returns the env, the first published SHA and main's new tip.
func krcSetup(t *testing.T, script runner.Script) (*env, string, string) {
	t.Helper()
	e, first := keepResolvePublished(t, script)
	tip := e.moveMain(t, "shared.txt", mainSide)
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = writeCommit(t, e.wt, "more.txt", "more\n", "more work")
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	return e, first, tip
}

// krcRepublish has the keeper re-publish g1/a under its claim, as a pass's re-publishing
// steps do, and returns the pass result and the step names the keeper reported.
func krcRepublish(t *testing.T, e *env) (*Result, []string) {
	t.Helper()
	ctx := context.Background()
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	var steps []string
	o.steps = &stepper{fn: func(step, _ string) { steps = append(steps, step) }}
	res := &Result{}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: res}
	if err := k.claims().WithClaim(ctx, taskID, store.TaskPublished, func() error {
		return k.republish(ctx, taskID)
	}); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}
	return res, steps
}

func TestRepublishConflictWithBaseIsResolvedAndRepublished(t *testing.T) {
	t.Parallel()
	e, first, tip := krcSetup(t, keepResolveScript())

	res, steps := krcRepublish(t, e)
	if r := e.roleCalls(runner.RoleResolver); r != 1 {
		t.Fatalf("resolver calls = %d, want 1\n%s", r, e.out)
	}
	tk, _ := e.o.Store.GetTask(context.Background(), taskID)
	if tk.Status != store.TaskPublished || len(res.Blocked) != 0 {
		t.Fatalf("task = %s (%q), blocked %+v; want published\n%s", tk.Status, tk.Reason, res.Blocked, e.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByAgent {
		t.Fatalf("rebased = %+v\n%s", res.Rebased, e.out)
	}
	krcAssertRepublished(t, e, first, tip)
	krcAssertPublishedOnce(t, res)
	krcAssertNoNewStep(t, steps)
}

func TestRepublishConflictWithRecordedResolutionSkipsResolver(t *testing.T) {
	t.Parallel()
	e, first, tip := krcSetup(t, runner.Script{})
	// rerere learns the resolution of the task's own commit onto main.
	e.recordResolution(t, tip)
	br, _ := e.o.Store.GetBranch(context.Background(), taskID)
	git(t, e.wt, "reset", "-q", "--hard", br.HeadSHA)

	res, steps := krcRepublish(t, e)
	if n := e.roleCalls(runner.RoleResolver); n != 0 {
		t.Fatalf("resolver calls = %d, want none\n%s", n, e.out)
	}
	tk, _ := e.o.Store.GetTask(context.Background(), taskID)
	if tk.Status != store.TaskPublished || len(res.Blocked) != 0 {
		t.Fatalf("task = %s (%q), blocked %+v; want published\n%s", tk.Status, tk.Reason, res.Blocked, e.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByRerere {
		t.Fatalf("rebased = %+v\n%s", res.Rebased, e.out)
	}
	krcAssertRepublished(t, e, first, tip)
	krcAssertPublishedOnce(t, res)
	krcAssertNoNewStep(t, steps)
}

func TestRepublishConflictResolverFailureBlocksWithRestackReason(t *testing.T) {
	t.Parallel()
	step := resolverStep(nil) // leaves the conflict markers
	step.Output = []byte(`{"summary":"could not merge the two lines","resolved":[]}`)
	e, first, _ := krcSetup(t, runner.Script{runner.RoleResolver: {step}})
	before, _ := e.o.Store.GetBranch(context.Background(), taskID)

	res, steps := krcRepublish(t, e)
	if n := e.roleCalls(runner.RoleResolver); n != 1 {
		t.Fatalf("resolver calls = %d, want 1\n%s", n, e.out)
	}
	tk, _ := e.o.Store.GetTask(context.Background(), taskID)
	if tk.Status != store.TaskBlocked || !strings.HasPrefix(tk.Reason, "keeper: moving onto origin/main ") ||
		!strings.Contains(tk.Reason, "failed at the resolver in shared.txt") || !strings.Contains(tk.Reason, "could not merge the two lines") ||
		strings.Contains(tk.Reason, "re-publishing failed") {
		t.Fatalf("task = %s (%q), want blocked with the restack's resolver reason\n%s", tk.Status, tk.Reason, e.out)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].Reason != tk.Reason {
		t.Errorf("blocked = %+v", res.Blocked)
	}
	if after, _ := e.o.Store.GetBranch(context.Background(), taskID); after.HeadSHA != before.HeadSHA {
		t.Errorf("head = %s, want it put back at %s", after.HeadSHA, before.HeadSHA)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != first {
		t.Errorf("review branch = %s, want it left at %s", remote, first)
	}
	krcAssertNoNewStep(t, steps)
}

func TestRepublishConflictInPipelinedStepPushesOnlyAfterVerifier(t *testing.T) {
	t.Parallel()
	gitBin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(t.TempDir(), "review-at-verifier")
	// The verifier records where the remote's review branch is while it runs.
	verify := verdictStep("pass")
	verify.Shell = fmt.Sprintf("%q ls-remote origin refs/heads/%s > %q", gitBin, publish.ReviewRef(taskID), seen)
	e, first, tip := krcSetup(t, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verify},
	})

	ctx := context.Background()
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	st := syncer.NewStack[*Result]()
	p := st.Add(taskID, nil, &Result{})
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: p.Res, step: p}
	if err := k.claims().WithClaim(ctx, taskID, store.TaskPublished, func() error {
		return k.republish(ctx, taskID)
	}); err != nil {
		t.Fatalf("republish: %v\n%s", err, e.out)
	}
	if err := st.Drain(true, func(*syncer.Step[*Result]) {}); err != nil {
		t.Fatalf("deferred gate and publish: %v\n%s", err, e.out)
	}
	if n := e.roleCalls(runner.RoleVerifier); n != 1 {
		t.Fatalf("verifier calls = %d, want 1\n%s", n, e.out)
	}
	at, err := os.ReadFile(seen)
	if err != nil {
		t.Fatalf("the verifier did not record the review branch: %v\n%s", err, e.out)
	}
	if got, _, _ := strings.Cut(strings.TrimSpace(string(at)), "\t"); got != first {
		t.Fatalf("review branch was %s while the verifier ran, want still %s: pushed before the verifier", got, first)
	}
	krcAssertRepublished(t, e, first, tip)
	krcAssertPublishedOnce(t, p.Res)
}

func TestRepublishConflictWithQueuedWorkPushesNothingBeforeTheGate(t *testing.T) {
	t.Parallel()
	e, first, tip := krcSetup(t, runner.Script{})
	e.recordResolution(t, tip)
	br, _ := e.o.Store.GetBranch(context.Background(), taskID)
	git(t, e.wt, "reset", "-q", "--hard", br.HeadSHA)
	e.o.QueueWork = true

	res, _ := krcRepublish(t, e)
	tk, _ := e.o.Store.GetTask(context.Background(), taskID)
	if tk.Status != store.TaskPublished || len(res.Blocked) != 0 {
		t.Fatalf("task = %s (%q), blocked %+v; want published\n%s", tk.Status, tk.Reason, res.Blocked, e.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByRerere {
		t.Fatalf("rebased = %+v\n%s", res.Rebased, e.out)
	}
	if len(res.Republished) != 0 {
		t.Fatalf("republished = %+v, want none before the queued gate\n%s", res.Republished, e.out)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != first {
		t.Fatalf("review branch = %s, want it left at %s until the queued gate passes\n%s", remote, first, e.out)
	}
}

// krcAssertPublishedOnce checks the task was re-published exactly once.
func krcAssertPublishedOnce(t *testing.T, res *Result) {
	t.Helper()
	if len(res.Republished) != 1 || res.Republished[0].TaskID != taskID {
		t.Fatalf("republished = %+v, want %s once", res.Republished, taskID)
	}
}

// krcAssertRepublished checks the review branch moved off first to the recorded published SHA,
// which contains main's tip.
func krcAssertRepublished(t *testing.T, e *env, first, tip string) {
	t.Helper()
	br, _ := e.o.Store.GetBranch(context.Background(), taskID)
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == first || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first published %s, recorded %s\n%s", remote, first, br.PublishedSHA, e.out)
	}
	git(t, e.root, "fetch", "-q", "origin")
	if out := git(t, e.root, "merge-base", "--is-ancestor", tip, remote); out != "" {
		t.Fatalf("merge-base: %s", out)
	}
	if strings.Contains(e.out.String(), "re-publishing failed") {
		t.Errorf("output reports a failed re-publish:\n%s", e.out)
	}
}

// krcAssertNoNewStep checks the keeper reported no step but its existing restack of g1/a and
// the gate that follows it.
func krcAssertNoNewStep(t *testing.T, steps []string) {
	t.Helper()
	restacked := false
	for _, s := range steps {
		switch s {
		case "restack " + taskID:
			restacked = true
		case "keeper gate " + taskID, "":
		default:
			t.Errorf("step %q reported, want only the restack and gate of %s", s, taskID)
		}
	}
	if !restacked {
		t.Errorf("steps = %q, want the restack of %s", steps, taskID)
	}
}
