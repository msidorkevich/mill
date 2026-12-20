package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// flakyGateCheck returns a gate that fails while the marker file is missing and creates it.
func flakyGateCheck(t *testing.T) (check, marker string) {
	t.Helper()
	marker = filepath.Join(t.TempDir(), "marker")
	return fmt.Sprintf("[ -f %q ] || { touch %q; exit 1; }", marker, marker), marker
}

// flakyGateCount counts the task's gates: the passed and failed ones and the flaky ones.
func flakyGateCount(t *testing.T, e *env) int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == "task-gate" {
			n++
		}
	}
	return n
}

// flakyGateHeld checks g1/a is held from status, approved, and its head was not gated; it
// returns its branch.
func flakyGateHeld(t *testing.T, e *env, status string) store.Branch {
	t.Helper()
	ctx := context.Background()
	tk := fixApproveTask(t, e)
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != status || !tk.Approved {
		t.Fatalf("task = %s from %q approved=%v (%s), want it held from %s\n%s", tk.Status, tk.RestackBlockedFrom, tk.Approved, tk.Reason, status, e.out)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if !br.FlakyAtHead() || br.GateSHA == br.HeadSHA || br.HeadSHA != git(t, e.wt, "rev-parse", "HEAD") {
		t.Fatalf("branch = %+v, want its head flaky and not gated", br)
	}
	goals, err := e.o.Store.ListGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != 2 || goals[1].Status != store.GoalDraft {
		t.Fatalf("goals = %+v, want one draft to fix the gate", goals)
	}
	return br
}

// flakyGatePublished is a published, approved g1/a with a pull request that conflicts with the
// moved base branch; rerere resolves the conflict.
func flakyGatePublished(t *testing.T) (e *env, marker, sha string) {
	t.Helper()
	ctx := context.Background()
	check, marker := flakyGateCheck(t)
	e = setup(t, check, nil)
	e.o.Pipeline.Cfg.GateRerun = true
	e.o.Cfg.GateRerun = true
	e.o.Pipeline.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	e.o.Cfg.AutoApproveFlakyFix = false
	if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
		t.Fatal(err)
	}
	pr, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Store.DB().Exec(`UPDATE branches SET pr_url = 'https://example.com/pr/1'`); err != nil {
		t.Fatal(err)
	}
	e.recordResolution(t, e.moveMain(t, "shared.txt", mainSide))
	return e, marker, pr.SHA
}

func TestKeepFlakyGateHoldsThePublishedTask(t *testing.T) {
	t.Parallel()
	e, marker, sha := flakyGatePublished(t)
	ref := "refs/heads/" + publish.ReviewRef(taskID)
	held := func(gates int) {
		t.Helper()
		br := flakyGateHeld(t, e, store.TaskPublished)
		if br.PublishedSHA != sha || br.PRURL != "https://example.com/pr/1" || git(t, e.bare, "rev-parse", ref) != sha {
			t.Fatalf("branch = %+v, want it published at %s with its pull request", br, sha)
		}
		if n := flakyGateCount(t, e); n != gates {
			t.Fatalf("%d gates, want %d\n%s", n, gates, e.out)
		}
	}
	res := e.pass(t)
	gates := flakyGateCount(t, e)
	held(gates)
	if len(res.Blocked) != 1 || len(res.Fixed) != 0 || len(res.Republished) != 0 {
		t.Errorf("result = %+v", res)
	}
	for range 2 {
		e.pass(t)
		held(gates)
	}
	// The base moved and the gate is flaky again: held again at the new head.
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	e.moveMain(t, "other.txt", "one\n")
	e.pass(t)
	held(flakyGateCount(t, e))
	if n := flakyGateCount(t, e); n == gates {
		t.Error("the moved task was not gated")
	}
	if n := e.roleCalls(runner.RoleImplementer) + e.roleCalls(runner.RoleResolver) + e.roleCalls(runner.RoleVerifier); n != 0 {
		t.Errorf("%d agents ran for the held task", n)
	}
	// It moved again and the gate passes outright.
	e.moveMain(t, "other.txt", "two\n")
	e.pass(t)
	if tk := fixApproveTask(t, e); tk.Status != store.TaskPublished || !tk.Approved {
		t.Errorf("task = %s approved=%v (%s)\n%s", tk.Status, tk.Approved, tk.Reason, e.out)
	}
	if git(t, e.bare, "rev-parse", ref) == sha {
		t.Error("the task was not re-published")
	}
}

func TestKeepFlakyGateHeldTaskLandsWhenMerged(t *testing.T) {
	t.Parallel()
	e, _, sha := flakyGatePublished(t)
	e.pass(t)
	flakyGateHeld(t, e, store.TaskPublished)
	git(t, e.root, "merge", "-q", "-s", "ours", "-m", "merge", sha)
	git(t, e.root, "push", "-q", "origin", "main")
	e.pass(t)
	if tk := fixApproveTask(t, e); tk.Status != store.TaskLanded {
		t.Errorf("task = %s (%s), want landed\n%s", tk.Status, tk.Reason, e.out)
	}
}

func TestKeepFlakyGateKeepsTheResolvedBranch(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		blocked bool // a restack blocked it before: the sync's executor moves it
		verdict string
	}{{"keep", false, "pass"}, {"sync retry", true, "pass"}, {"verdict fail", false, "fail"}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			check, _ := flakyGateCheck(t)
			e := setup(t, check, runner.Script{
				runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
				runner.RoleVerifier: {verdictStep(c.verdict)},
			})
			e.o.Cfg.GateRerun = true
			e.o.Pipeline.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
			e.o.Cfg.AutoApproveFlakyFix = false
			if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
				t.Fatal(err)
			}
			if c.blocked {
				if err := e.o.Store.BlockRestack(ctx, taskID, store.TaskVerified, "a conflict"); err != nil {
					t.Fatal(err)
				}
			}
			e.moveMain(t, "shared.txt", mainSide)
			e.pass(t)
			if c.verdict == "fail" {
				br, err := e.o.Store.GetBranch(ctx, taskID)
				if err != nil || br.HeadSHA != e.head || br.FlakyAtHead() {
					t.Errorf("branch = %+v, %v; want it back at %s", br, err, e.head)
				}
				return
			}
			held := flakyGateHeld(t, e, store.TaskVerified)
			if got := git(t, e.wt, "show", "HEAD:shared.txt"); got+"\n" != resolved {
				t.Errorf("shared.txt = %q, want the resolution", got)
			}
			gates := flakyGateCount(t, e)
			e.pass(t)
			if n := flakyGateCount(t, e); n != gates {
				t.Errorf("%d gates after another pass, want %d", n, gates)
			}
			if err := e.o.Store.ClearApproval(ctx, taskID, "test: stay verified"); err != nil {
				t.Fatal(err)
			}
			e.moveMain(t, "other.txt", "one\n")
			e.pass(t)
			if tk := fixApproveTask(t, e); tk.Status != store.TaskVerified {
				t.Errorf("task = %s (%s), want verified\n%s", tk.Status, tk.Reason, e.out)
			}
			br, err := e.o.Store.GetBranch(ctx, taskID)
			if err != nil || br.HeadSHA == held.HeadSHA || br.GateSHA != br.HeadSHA {
				t.Errorf("branch = %+v, %v; want it gated at a new head", br, err)
			}
			if r, v := e.roleCalls(runner.RoleResolver), e.roleCalls(runner.RoleVerifier); r != 1 || v != 1 {
				t.Errorf("%d resolver and %d verifier runs, want one each", r, v)
			}
		})
	}
}

func TestKeepFlakyGateOfAFixerIsGatedAgainBeforeThePublish(t *testing.T) {
	t.Parallel()
	check, marker := flakyGateCheck(t)
	e := fixApproveSetup(t, check, runner.Script{
		runner.RoleImplementer: {implStep(nil)},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	e.o.Cfg.GateRerun = false // the restack gate fails once and is not re-run
	// The fixer's gate has a marker of its own, so it is flaky too.
	e.o.Pipeline.Cfg.CheckCmd = fmt.Sprintf("[ -f %q ] || { touch %q; exit 1; }", marker+"2", marker+"2")
	e.pass(t)
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var published, fixerFlaky bool
	for _, ev := range evs {
		var d struct {
			Attempt int  `json:"attempt"`
			Publish bool `json:"publish"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		published = published || (ev.Kind == "task-gate" && d.Publish)
		fixerFlaky = fixerFlaky || (ev.Kind == "gate-flaky" && d.Attempt > 0)
	}
	if !fixerFlaky || !published {
		t.Errorf("flaky fixer gate %v, gate of the publish %v; want both\n%s", fixerFlaky, published, e.out)
	}
	if pending, err := pipeline.FlakyBlockPending(context.Background(), e.o.Store, taskID); err != nil || pending {
		t.Errorf("a flaky block is pending: %v, %v", pending, err)
	}
}
