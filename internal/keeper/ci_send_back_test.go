package keeper

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// rsbFindings are the findings of the latest attempt-findings event of g1/a.
func rsbFindings(t *testing.T, e *ciFixEnv) []prompt.Finding {
	t.Helper()
	evs := fixNothingEvents(t, e, "attempt-findings")
	if len(evs) == 0 {
		t.Fatalf("no findings recorded\n%s", e.out)
	}
	b, err := json.Marshal(evs[len(evs)-1]["findings"])
	if err != nil {
		t.Fatal(err)
	}
	var fs []prompt.Finding
	if err := json.Unmarshal(b, &fs); err != nil {
		t.Fatal(err)
	}
	return fs
}

// rsbWantSentBack fails unless the pass with result res sent g1/a back, without an agent run,
// for the failure of ciFixChecks at the commit sha, the latest CI record.
func rsbWantSentBack(t *testing.T, e *ciFixEnv, res Result, sha string) {
	t.Helper()
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want only a send-back\n%s", len(e.fake.Calls()), res, e.out)
	}
	tk := ciFixStatus(t, e)
	if want := "CI failed at " + short(sha) + ": unit, e2e"; tk.Status != store.TaskPending || !tk.SentBack || tk.Reason != want {
		t.Fatalf("task = %s %q, sent back %v; want pending, sent back with %q\n%s", tk.Status, tk.Reason, tk.SentBack, want, e.out)
	}
	rec := staleBaseLatest(t, e)
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 1 || evs[0]["seq"] != float64(rec.Seq) || evs[0]["sha"] != sha {
		t.Fatalf("ci-fix-started events = %v; want one with seq %d sha %s", evs, rec.Seq, sha)
	}
	if want := taskID + ": CI failed at " + short(sha) + " (unit, e2e); sent back to the implementer\n"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

// rsbPass makes CI fail with ciFixChecks and runs a pass that must send g1/a back; it returns
// the published head CI tested.
func rsbPass(t *testing.T, e *ciFixEnv) string {
	t.Helper()
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	rsbWantSentBack(t, e, e.pass(t), pub)
	return pub
}

func TestCIFailureSendBackFindingsHoldChecksAndLogExcerpts(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	checks := slices.Clone(ciFixChecks)
	checks[1].Log = "hello_test.go:12: got hi\n"
	e.ciFixScript(t, "failure", checks...)
	pub := e.ciFixPublished(t)

	rsbWantSentBack(t, e, e.pass(t), pub)
	fs := rsbFindings(t, e)
	if len(fs) != 2 {
		t.Fatalf("findings = %+v, want one per failing check", fs)
	}
	for i, want := range [][]string{
		{"CI check `unit` failed", "https://ci.example/unit", "FAIL TestHello", "hello_test.go:12: got hi",
			"CI tested the published commit " + pub, "differs from it only by the parent"},
		{"CI check `e2e` failed", "https://ci.example/e2e", "timeout in login"},
	} {
		if fs[i].Source != "ci" || fs[i].Commit != pub {
			t.Errorf("finding %d = %+v, want source ci at %s", i, fs[i], pub)
		}
		for _, w := range want {
			if !strings.Contains(fs[i].Issue, w) {
				t.Errorf("finding %d lacks %q:\n%s", i, w, fs[i].Issue)
			}
		}
	}
}

func TestCIFailureWithoutFailingCheckSendsBackOneFindingWithURL(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", hook.StatusCheck{Name: "lint", State: "success"})
	pub := e.ciFixPublished(t)

	e.pass(t)
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPending || !tk.SentBack || !strings.HasPrefix(tk.Reason, "CI failed at "+short(pub)+": ") {
		t.Fatalf("task = %s %q, sent back %v; want sent back for the CI failure\n%s", tk.Status, tk.Reason, tk.SentBack, e.out)
	}
	fs := rsbFindings(t, e)
	if len(fs) != 1 || fs[0].Source != "ci" || !strings.Contains(fs[0].Issue, "no failing check") || !strings.Contains(fs[0].Issue, "https://example.test/pr/1") {
		t.Fatalf("findings = %+v; want one that says no check failed and gives the CI URL", fs)
	}
}

func TestCIFailureSendBackReopensDoneGoal(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	ctx := context.Background()
	if err := e.o.Store.SetGoalStatus(ctx, "g1", store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	rsbPass(t, e)
	if g, err := e.o.Store.GetGoal(ctx, "g1"); err != nil || g.Status != store.GoalApproved {
		t.Fatalf("goal = %+v, %v; want approved", g, err)
	}
	if want := taskID + ": goal g1 was done; reopened (approved)\n"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

// rsbStaleWithoutSlot publishes g1/a, makes CI fail at its published head, moves the base so that
// the branch does (conflict) or does not conflict with it, and runs the CI step without a free
// agent slot. The task must be left exactly as it was: not sent back, moved or re-published, and
// the failure not marked as acted on. It returns the published head, the base tip and the gate.
func rsbStaleWithoutSlot(t *testing.T, e *ciFixEnv, conflict bool) (old, tip string, g *kslotGate) {
	t.Helper()
	ctx := context.Background()
	e.ciFixScript(t, "failure", ciFixChecks...)
	e.pass(t)
	before, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	g = &kslotGate{}
	kslotInstall(e.env, g)
	if conflict {
		tip = e.moveMain(t, "shared.txt", mainSide)
	} else {
		tip = e.moveMain(t, "other.txt", "other\n")
	}
	e.o.Cfg.CIFix = true
	res := rsbFixCI(t, e)
	if !kslotSkippedForSlot(res) || len(e.fake.Calls()) != 0 || len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want the restack skipped for max_parallel\n%s", len(e.fake.Calls()), res, e.out)
	}
	if tk := ciFixStatus(t, e); !store.IsPublished(tk.Status) || tk.SentBack {
		t.Fatalf("task = %s %q, sent back %v; want it left published", tk.Status, tk.Reason, tk.SentBack)
	}
	after, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if after.HeadSHA != before.HeadSHA || after.PublishedSHA != before.PublishedSHA || git(t, e.wt, "rev-parse", "HEAD") != before.HeadSHA {
		t.Fatalf("branch = %+v, was %+v; want it unchanged", after, before)
	}
	if n := cbmEventCount(t, e); n != 0 {
		t.Fatalf("events acting on the CI failure = %d, want none", n)
	}
	return before.PublishedSHA, tip, g
}

// rsbFixCI runs the CI step on its own: a full pass's sync would meet a conflict first.
func rsbFixCI(t *testing.T, e *ciFixEnv) Result {
	t.Helper()
	git(t, e.root, "fetch", "-q", "origin")
	o := e.o
	o.Claimer = store.NewClaimer("keep")
	var res Result
	k := &keeper{Options: o, upstream: "origin/main", res: &res}
	if err := k.fixCI(context.Background()); err != nil {
		t.Fatalf("fixCI: %v\n%s", err, e.out)
	}
	return res
}

// rsbWantRepublishedOnTip fails unless g1/a is published at a new head that holds tip and was
// not sent back.
func rsbWantRepublishedOnTip(t *testing.T, e *ciFixEnv, res Result, old, tip string) {
	t.Helper()
	pub := e.ciFixPublished(t)
	if tk := ciFixStatus(t, e); !store.IsPublished(tk.Status) || tk.SentBack || len(res.Republished) != 1 || len(res.Blocked) != 0 || pub == old {
		t.Fatalf("task = %s %q, published %s (was %s), result = %+v; want it re-published\n%s", tk.Status, tk.Reason, pub, old, res, e.out)
	}
	git(t, e.root, "merge-base", "--is-ancestor", tip, pub)
	if n := len(fixNothingEvents(t, e, CIFixStartedEvent)); n != 0 {
		t.Fatalf("ci-fix-started events = %d, want none", n)
	}
}

func TestCIFailureOnConflictingStaleBaseIsRestackedOnceAgentSlotIsFree(t *testing.T) {
	t.Parallel()
	for name, run := range map[string]func(*testing.T, *ciFixEnv) Result{
		"full pass": func(t *testing.T, e *ciFixEnv) Result {
			e.ciFixScript(t, "pending") // at the new head, which this pass queries
			return e.pass(t)
		},
		"CI step": rsbFixCI,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := ciFixSetup(t, "true", runner.Script{
				runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
				runner.RoleVerifier: {verdictStep("pass")},
			}, false)
			old, tip, g := rsbStaleWithoutSlot(t, e, true)
			g.free, g.asked = true, nil

			res := run(t, e)
			rsbWantRepublishedOnTip(t, e, res, old, tip)
			if len(g.asked) != 1 || g.released != 1 {
				t.Fatalf("slots asked for %v, released %d; want one", g.asked, g.released)
			}
		})
	}
}

// The base does not move again between the passes: the failure itself must stay due.
func TestCIFailureOnStaleBaseWithRedGateIsFixedOnceAgentSlotIsFree(t *testing.T) {
	t.Parallel()
	// The gate is red once the branch holds the new base, until the fixer's change.
	e := ciFixSetup(t, "test ! -e other.txt || test -e fixed.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"fixed.txt": "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, false)
	old, tip, g := rsbStaleWithoutSlot(t, e, false)
	g.free, g.asked = true, nil

	res := e.pass(t)
	rsbWantRepublishedOnTip(t, e, res, old, tip)
	if len(res.Fixed) != 1 || len(e.ciFixImplPrompts()) != 1 {
		t.Fatalf("result = %+v, implementer runs = %d; want the red gate fixed\n%s", res, len(e.ciFixImplPrompts()), e.out)
	}
	// The restack and its fixer share one slot: with max_parallel 1 a second is never free.
	if len(g.asked) != 1 || g.released != 1 {
		t.Fatalf("slots asked for %v, released %d; want one", g.asked, g.released)
	}
}
