package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// flakyGoalApproved approves t1 and returns its row.
func flakyGoalApproved(t *testing.T, o Options) store.Task {
	t.Helper()
	ctx := context.Background()
	if err := o.Store.ApproveTask(ctx, "t1", 1); err != nil {
		t.Fatal(err)
	}
	tk, err := o.Store.GetTask(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// flakyGoalGoals returns every goal of the store.
func flakyGoalGoals(t *testing.T, o Options) []store.Goal {
	t.Helper()
	goals, err := o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return goals
}

func TestGateAtHeadFlakyTestGetsOneDraftFixGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, phase := range []string{"publish", "sync", "keeper", "rebase"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			o, _, br, _ := flakyFixture(t, "exit 0")
			o.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
			before := flakyGoalApproved(t, o)
			for range 2 { // the second flake finds the goal of the first
				g, err := GateAtHead(ctx, o, before, br, phase)
				var fe *FlakyGateError
				if phase == PhaseRebase {
					if err != nil || !g.Passed {
						t.Fatalf("gate = %+v, %v; want a pass", g, err)
					}
				} else if !errors.As(err, &fe) || len(fe.Goals) != 1 || fe.Goals[0] != "g1" {
					t.Fatalf("gate = %+v, %v; want it flaky, to be fixed by g1", g, err)
				}
			}
			after, err := o.Store.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if after.Status != store.TaskVerified || after.Phase != before.Phase || !after.Approved || after.ApprovedAttempt != 1 {
				t.Errorf("task = %+v, want it verified and approved as before", after)
			}
			goals := flakyGoalGoals(t, o)
			if len(goals) != 1 || goals[0].Status != store.GoalDraft || goals[0].Title != "Fix the flaky test TestA" {
				t.Fatalf("goals = %+v, want one draft to fix TestA", goals)
			}
			p, err := plan.Parse(goals[0].Plan)
			if err != nil {
				t.Fatal(err)
			}
			if err := p.Validate(plan.Options{}); err != nil {
				t.Fatalf("the stored plan is not valid: %v", err)
			}
			log := filepath.Join(o.Paths.Runs, "t1", phase, "gate-1.log")
			for _, want := range []string{"the test TestA.", "task t1, the " + phase + " gate", log, "    FAIL\n", "flaky in 0 earlier gate(s)"} {
				if !strings.Contains(p.Tasks[0].Spec, want) {
					t.Errorf("spec lacks %q:\n%s", want, p.Tasks[0].Spec)
				}
			}
			if out := o.Out.(*bytes.Buffer).String(); strings.Count(out, "created goal g1 (draft): Fix the flaky test TestA") != 1 {
				t.Errorf("output names the new goal not exactly once:\n%s", out)
			}
		})
	}
}

func TestPublishFlakyGateHoldsTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, status := range []string{store.TaskVerified, store.TaskPublished, store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			o, bare, br, _ := flakyHoldFixture(t)
			flakyGoalApproved(t, o)
			if status != store.TaskVerified {
				if _, err := Publish(ctx, o); err != nil {
					t.Fatal(err)
				}
				if status != store.TaskPublished {
					storetest.SetStatus(t, o.Store, "t1", status)
				}
				if err := os.WriteFile(filepath.Join(br.Worktree, "more.txt"), []byte("more\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				git(t, br.Worktree, "add", "more.txt")
				git(t, br.Worktree, "commit", "-q", "-m", "more")
				br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
				if err := o.Store.SetBranchHead(ctx, br); err != nil {
					t.Fatal(err)
				}
			} else if err := o.Store.SetBranchGate(ctx, "t1", ""); err != nil {
				t.Fatal(err)
			}
			refs, before := git(t, bare, "for-each-ref"), flakyHoldBranch(t, o)
			r := Republish(ctx, o, nil)
			if reason, ok := FlakyHeld(r.Err); !ok || r.Outcome != Failed || !strings.Contains(reason, "flaky test TestA: its fix is proposed as g1") {
				t.Fatalf("result = %+v, want a flaky refusal", r)
			}
			tk, err := o.Store.GetTask(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != status || !tk.Approved {
				t.Errorf("task = %s from %q approved=%v, want it held from %s and approved", tk.Status, tk.RestackBlockedFrom, tk.Approved, status)
			}
			after := flakyHoldBranch(t, o)
			if !after.FlakyAtHead() || after.GateSHA == after.HeadSHA || after.PublishedSHA != before.PublishedSHA {
				t.Errorf("branch = %+v, want its head flaky and not gated, published as before (%s)", after, before.PublishedSHA)
			}
			if got := git(t, bare, "for-each-ref"); got != refs {
				t.Errorf("remote refs changed:\n%s\nwere\n%s", got, refs)
			}
			if goals := flakyGoalGoals(t, o); len(goals) != 1 {
				t.Errorf("goals = %+v, want one", goals)
			}
			evs, err := o.Store.TaskEvents(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			var d store.GateFlakyBlockedData
			for _, e := range evs {
				if e.Kind == "gate-flaky-blocked" {
					if err := json.Unmarshal(e.Data, &d); err != nil {
						t.Fatal(err)
					}
				}
			}
			if d.Phase != "publish" || d.Head != after.HeadSHA || len(d.Goals) != 1 {
				t.Errorf("gate-flaky-blocked = %+v", d)
			}
		})
	}
}

// flakyHoldFixture is flakyFixture with a passing re-run, returning the bare remote.
func flakyHoldFixture(t *testing.T) (Options, string, store.Branch, string) {
	t.Helper()
	o, _, br, argv := flakyFixture(t, "exit 0")
	return o, git(t, o.Paths.Root, "remote", "get-url", "origin"), br, argv
}

func flakyHoldBranch(t *testing.T, o Options) store.Branch {
	t.Helper()
	br, err := o.Store.GetBranch(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return br
}

func TestGateAtHeadFlakyGateWhenTheFixGoalCannotBeCreated(t *testing.T) {
	t.Parallel()
	o, _, br, _ := flakyFixture(t, "exit 0")
	tk := flakyGoalApproved(t, o)
	if _, err := o.Store.DB().Exec(`DROP TABLE flaky_fixes`); err != nil {
		t.Fatal(err)
	}
	g, err := GateAtHead(context.Background(), o, tk, br, "sync")
	var fe *FlakyGateError
	if !errors.As(err, &fe) || len(fe.Goals) != 0 || !strings.Contains(fe.Reason, "could not propose its fix") {
		t.Fatalf("gate = %+v, %v; want it flaky without a goal", g, err)
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 0 {
		t.Errorf("goals = %+v, want none", goals)
	}
	out := o.Out.(*bytes.Buffer).String()
	if !strings.Contains(out, "no such table: flaky_fixes") || !strings.Contains(out, "plan the fix by hand") {
		t.Errorf("output hides the error:\n%s", out)
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 1 {
		t.Errorf("gate-flaky events = %d, want 1", len(evs))
	}
}

// flakyGoalCancelOut cancels the gate when the flaky line is printed, before a goal is
// proposed.
type flakyGoalCancelOut struct {
	bytes.Buffer
	cancel func()
}

func (w *flakyGoalCancelOut) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte("gate flaky")) {
		w.cancel()
	}
	return w.Buffer.Write(p)
}

func TestGateAtHeadFlakyGateInterruptedProposesNothing(t *testing.T) {
	t.Parallel()
	o, tk, br, _ := flakyFixture(t, "exit 0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := &flakyGoalCancelOut{cancel: cancel}
	o.Out = out
	// Interrupted after the re-run: it failed, but is no flaky gate to hold the task for.
	var fe *FlakyGateError
	if _, err := GateAtHead(ctx, o, tk, br, "sync"); err == nil || errors.As(err, &fe) {
		t.Errorf("err = %v, want an interrupted gate", err)
	}
	if evs := flakyEvents(t, o.Store); len(evs) != 1 {
		t.Fatalf("gate-flaky events = %d, want 1:\n%s", len(evs), out.String())
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 0 || strings.Contains(out.String(), "by hand") {
		t.Errorf("goals = %+v, want none from an interrupted gate:\n%s", goals, out.String())
	}
}
