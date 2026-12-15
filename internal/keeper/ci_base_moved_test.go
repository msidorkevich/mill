package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// cbmEventCount is the number of events of g1/a recording a keeper action on a CI failure.
func cbmEventCount(t *testing.T, e *ciFixEnv) int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		switch ev.Kind {
		case CIFixStartedEvent, CIStaleBaseEvent, CIRepublishedEvent, CIFixNothingEvent:
			n++
		}
	}
	return n
}

// cbmHandled publishes g1/a with ci_fix on, makes CI fail at its published head and runs a pass
// in which the fixer commits nothing. It returns the env and the published head.
func cbmHandled(t *testing.T) (*ciFixEnv, string) {
	t.Helper()
	e := ciFixSetup(t, "true", runner.Script{
		runner.RoleImplementer: {implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.o.Cfg.MaxAttempts = 1
	e.o.Pipeline.Cfg.MaxAttempts = 1
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	e.pass(t)
	if n := len(fixNothingEvents(t, e, CIFixNothingEvent)); n != 1 || e.ciFixPublished(t) != pub {
		t.Fatalf("ci-fix-nothing events = %d, published %s; want 1 at %s\n%s", n, e.ciFixPublished(t), pub, e.out)
	}
	if n := len(e.ciFixImplPrompts()); n != 1 {
		t.Fatalf("implementer runs = %d, want 1\n%s", n, e.out)
	}
	return e, pub
}

func TestCIFailureHandledIsRestackedOnceBaseMoved(t *testing.T) {
	t.Parallel()
	e, old := cbmHandled(t)
	tip := e.moveMain(t, "other.txt", "other\n")

	res := e.pass(t)
	if n := len(e.ciFixImplPrompts()); n != 1 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("implementer runs = %d, result = %+v; want the fixer not run again\n%s", n, res, e.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].OntoSHA != tip || len(res.Republished) != 1 {
		t.Fatalf("result = %+v; want restacked onto %s and republished\n%s", res, tip, e.out)
	}
	want := taskID + ": CI failed at " + short(old) + " and the base moved since (" + short(tip) + "); restacking and waiting for the new CI result"
	if !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	rec := staleBaseLatest(t, e)
	evs := staleBaseEvents(t, e)
	if len(evs) != 1 || evs[0]["seq"] != float64(rec.Seq) || evs[0]["sha"] != old || evs[0]["target"] != tip {
		t.Fatalf("ci-stale-base events = %v; want seq %d sha %s target %s", evs, rec.Seq, old, tip)
	}
	if n := len(fixNothingEvents(t, e, CIFixStartedEvent)); n != 1 {
		t.Fatalf("ci-fix-started events = %d, want 1", n)
	}
	pub := e.ciFixPublished(t)
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if pub == old || remote != pub {
		t.Fatalf("published %s, review branch %s; want a new published head (was %s)", pub, remote, old)
	}
	if out := git(t, e.root, "merge-base", "--is-ancestor", tip, pub); out != "" {
		t.Fatalf("merge-base output = %q", out)
	}
}

func TestCIFailureHandledWithBaseUnchangedIsLeftAlone(t *testing.T) {
	t.Parallel()
	e, pub := cbmHandled(t)
	n := cbmEventCount(t, e)

	res := e.pass(t)
	if len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want nothing done\n%s", res, e.out)
	}
	if got := cbmEventCount(t, e); got != n {
		t.Fatalf("events = %d, want %d", got, n)
	}
	if got := e.ciFixPublished(t); got != pub {
		t.Fatalf("published = %s, want %s", got, pub)
	}
	if n := len(e.ciFixImplPrompts()); n != 1 {
		t.Fatalf("implementer runs = %d, want 1", n)
	}
}

func TestCIFailureBaseMovedRestackIsNotRepeatedAtSameTip(t *testing.T) {
	t.Parallel()
	e, _ := cbmHandled(t)
	tip := e.moveMain(t, "other.txt", "other\n")
	if res := e.pass(t); len(res.Rebased) != 1 {
		t.Fatalf("result = %+v; want a restack\n%s", res, e.out)
	}
	pub := e.ciFixPublished(t)
	// CI has not finished at the restacked head: the old failure stays the latest result.
	if err := os.Remove(e.script); err != nil {
		t.Fatal(err)
	}
	n := cbmEventCount(t, e)

	res := e.pass(t)
	if len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want nothing done at the same tip\n%s", res, e.out)
	}
	if got := cbmEventCount(t, e); got != n {
		t.Fatalf("events = %d, want %d", got, n)
	}
	if got := e.ciFixPublished(t); got != pub {
		t.Fatalf("published = %s, want %s", got, pub)
	}
	evs := staleBaseEvents(t, e)
	if len(evs) != 1 || evs[0]["target"] != tip {
		t.Fatalf("ci-stale-base events = %v; want one with target %s", evs, tip)
	}
}

// cbmChild is the task stacked on g1/a in the stacked base-moved test.
const cbmChild = "g1/c"

// cbmEvents returns the data of the events of kind of task id.
func cbmEvents(t *testing.T, e *ciFixEnv, id, kind string) []map[string]any {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != kind {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// cbmBranch is the branch row of task id.
func cbmBranch(t *testing.T, e *ciFixEnv, id string) store.Branch {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// cbmStackedSetup publishes g1/a and g1/c stacked on it, with ci_fix on and a status hook that
// reports the scripted document for g1/c, success for every other task and no PR when asked
// for a branch's PR state.
func cbmStackedSetup(t *testing.T) *ciFixEnv {
	t.Helper()
	e := &ciFixEnv{env: setupWith(t, "true", runner.Script{
		runner.RoleImplementer: {implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, taskspec.Spec{ID: "c", Title: "Task c", Kind: "implement", Spec: "add c",
		Acceptance: []string{"c exists"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}}), now: time.Unix(0, 0)}
	ctx := context.Background()
	wt := filepath.Join(t.TempDir(), "c")
	name := "mill/" + cbmChild
	git(t, e.root, "worktree", "add", "-q", "-b", name, wt, e.head)
	head := writeCommit(t, wt, "c.txt", "child\n", "work on c")
	if err := e.o.Store.SaveBranch(ctx, store.Branch{TaskID: cbmChild, Name: name, Base: "mill/" + taskID, BaseSHA: e.head,
		StartSHA: e.head, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Store.AppendEvent(ctx, "task-verdict", "g1", cbmChild, map[string]any{"attempt": 1, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.o.Store, cbmChild, store.TaskVerified)
	for _, id := range []string{taskID, cbmChild} {
		if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: id}); err != nil {
			t.Fatalf("publish %s: %v", id, err)
		}
	}
	dir := t.TempDir()
	e.script, e.calls = filepath.Join(dir, "status.json"), filepath.Join(dir, "calls")
	ok := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(ok, []byte(`{"schema":"`+hook.StatusSchema+`","state":"success","checks":[]}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"pr-state"'*) echo '{"schema":"mill/pr-state@1","number":0,"state":"none","target":"","url":""}';; *'"task_id":"` + cbmChild + `"'*) cat '` + e.script + `' || exit 4;; *) cat '` + ok + `';; esac`
	e.o.Cfg.StatusInterval = config.Duration{Duration: ciFixInterval}
	e.o.Cfg.CIFix = true
	e.o.Cfg.MaxAttempts = 1
	e.o.Pipeline.Cfg.MaxAttempts = 1
	e.o.Now = func() time.Time { return e.now }
	return e
}

func TestCIFailureOfStackedTaskIsRestackedOnceParentHeadMovedNotBaseMoved(t *testing.T) {
	t.Parallel()
	e := cbmStackedSetup(t)
	ctx := context.Background()
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := cbmBranch(t, e, cbmChild).PublishedSHA
	e.pass(t)
	if n := len(cbmEvents(t, e, cbmChild, CIFixNothingEvent)); n != 1 || cbmBranch(t, e, cbmChild).PublishedSHA != old {
		t.Fatalf("ci-fix-nothing events of %s = %d; want 1 at %s\n%s", cbmChild, n, old, e.out)
	}
	if n := len(e.ciFixImplPrompts()); n != 1 {
		t.Fatalf("implementer runs = %d, want 1\n%s", n, e.out)
	}

	// The remote base moves; the child's restack target is its parent's head, which did not.
	e.moveMain(t, "other.txt", "other\n")
	e.now = e.now.Add(ciFixInterval)
	res := e.pass(t)
	for _, r := range res.Rebased {
		if r.TaskID == cbmChild {
			t.Fatalf("result = %+v; want %s not restacked for a base move\n%s", res, cbmChild, e.out)
		}
	}
	if evs := cbmEvents(t, e, cbmChild, CIStaleBaseEvent); len(evs) != 0 || cbmBranch(t, e, cbmChild).PublishedSHA != old {
		t.Fatalf("ci-stale-base events = %v, published %s; want none at %s\n%s", evs, cbmBranch(t, e, cbmChild).PublishedSHA, old, e.out)
	}

	// The parent's head moves and is published. The CI pass runs on its own: a full pass's
	// sync would restack the child onto the parent's head first.
	pbr := cbmBranch(t, e, taskID)
	tip := writeCommit(t, pbr.Worktree, "a2.txt", "more\n", "more work on a")
	pbr.HeadSHA, pbr.GateSHA = tip, tip
	if err := e.o.Store.SaveBranch(ctx, pbr); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatalf("publish %s: %v", taskID, err)
	}
	git(t, e.root, "fetch", "-q", "--prune", "origin")
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	res = Result{}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res}
	if err := k.fixCI(ctx); err != nil {
		t.Fatalf("fixCI: %v\n%s", err, e.out)
	}
	if n := len(e.ciFixImplPrompts()); n != 1 {
		t.Fatalf("implementer runs = %d, want the fixer not run again\n%s", n, e.out)
	}
	var rebased bool
	for _, r := range res.Rebased {
		rebased = rebased || (r.TaskID == cbmChild && r.OntoSHA == tip)
	}
	if !rebased {
		t.Fatalf("result = %+v; want %s restacked onto %s\n%s", res, cbmChild, tip, e.out)
	}
	want := cbmChild + ": CI failed at " + short(old) + " and the base moved since (" + short(tip) + "); restacking and waiting for the new CI result"
	if !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	rec, found, err := cistatus.Latest(ctx, e.o.Store, cbmChild)
	if err != nil || !found {
		t.Fatalf("latest CI record = %+v, %v, %v", rec, found, err)
	}
	evs := cbmEvents(t, e, cbmChild, CIStaleBaseEvent)
	if len(evs) != 1 || evs[0]["seq"] != float64(rec.Seq) || evs[0]["sha"] != old || evs[0]["target"] != tip {
		t.Fatalf("ci-stale-base events = %v; want seq %d sha %s target %s", evs, rec.Seq, old, tip)
	}
	if n := len(cbmEvents(t, e, cbmChild, CIFixStartedEvent)); n != 1 {
		t.Fatalf("ci-fix-started events = %d, want 1", n)
	}
	pub := cbmBranch(t, e, cbmChild).PublishedSHA
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(cbmChild))
	if pub == old || remote != pub {
		t.Fatalf("published %s, review branch %s; want a new published head (was %s)", pub, remote, old)
	}
	if out := git(t, e.root, "merge-base", "--is-ancestor", tip, cbmBranch(t, e, cbmChild).HeadSHA); out != "" {
		t.Fatalf("merge-base output = %q", out)
	}
}
