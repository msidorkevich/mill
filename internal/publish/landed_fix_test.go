package publish

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// landedFix creates a landed goal that fixes tests; its one task landed in commit.
func landedFix(t *testing.T, s *store.Store, commit string, tests ...string) string {
	t.Helper()
	ctx := context.Background()
	names := []store.FlakyName{}
	for _, n := range tests {
		names = append(names, store.FlakyName{Kind: store.FlakyTest, Name: n})
	}
	pl := plan.Plan{Goal: "Fix it", Assumptions: []string{}, Tasks: []taskspec.Spec{
		{ID: "fix", Title: "Fix it", Kind: "test", Spec: "x", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"}}}
	_, id, err := s.ProposeFlakyFix(ctx, "seen", names, func([]store.FlakyName) (string, json.RawMessage, error) {
		raw, err := json.Marshal(pl)
		return "Fix it", raw, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, id, pl); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id+"/fix", store.TaskLanded)
	if err := s.SetGoalStatus(ctx, id, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-landed", id, id+"/fix", map[string]string{"commit": commit, "method": "squash"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// landedFixCommit puts a fix of TestA on the remote's main, which t1's branch lacks.
func landedFixCommit(t *testing.T, o Options) string {
	t.Helper()
	root := o.Paths.Root
	git(t, root, "commit", "-q", "--allow-empty", "-m", "fix")
	git(t, root, "push", "-q", "origin", "main")
	fix := git(t, root, "rev-parse", "HEAD")
	git(t, root, "reset", "-q", "--hard", "HEAD~1")
	return fix
}

func TestLandedFixHoldsTheTaskOfAFlakyGateWithoutANewGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, br, _ := flakyFixture(t, "exit 0")
	tk := flakyGoalApproved(t, o)
	landedFix(t, o.Store, landedFixCommit(t, o), "TestA")
	_, err := GateAtHead(ctx, o, tk, br, "sync")
	var fe *FlakyGateError
	if !errors.As(err, &fe) || len(fe.Goals) != 0 || fe.Reason != "flaky test TestA is fixed on main (g1); the next sync moves this task onto it" {
		t.Fatalf("gate = %v, want it flaky with a landed fix", err)
	}
	if err := fe.Hold(ctx, o.Store, store.TaskVerified); err != nil {
		t.Fatal(err)
	}
	if goals := flakyGoalGoals(t, o); len(goals) != 1 {
		t.Fatalf("goals = %+v, want only the landed one", goals)
	}
	// Flaky again without having been moved: its fix is proposed anew.
	if _, err = GateAtHead(ctx, o, tk, br, "sync"); !errors.As(err, &fe) || len(fe.Goals) != 1 || fe.Goals[0] != "g2" || len(fe.Landed) != 0 {
		t.Fatalf("second gate = %v, want the new goal g2\n%s", err, o.Out.(*bytes.Buffer))
	}
}

func TestLandedFixOfAStackedTaskNamesTheRetryUnlessItsParentHoldsTheFix(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const sync, retry = "the next sync moves this task onto it", "retry this task"
	for name, c := range map[string]struct {
		deps     map[string]bool // whether each holds the fix
		landed   bool            // the dependencies landed
		wantNext string
	}{
		"parent without it": {map[string]bool{"p": false}, false, retry},
		"parent with it":    {map[string]bool{"p": true}, false, sync},
		"landed parent":     {map[string]bool{"p": false}, true, sync},
		"fan-in with it":    {map[string]bool{"p": false, "q": true}, false, sync},
		"landed fan-in":     {map[string]bool{"p": false, "q": false}, true, retry},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			o, tk, br, _ := flakyFixture(t, "exit 0")
			fix := landedFixCommit(t, o)
			landedFix(t, o.Store, fix, "TestA")
			for id, holds := range c.deps {
				if err := o.Store.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "docs", Spec: "x", Size: "S"}); err != nil {
					t.Fatal(err)
				}
				head := br.BaseSHA
				if holds {
					head = fix
				}
				if err := o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/t/" + id, Base: "main", BaseSHA: br.BaseSHA, StartSHA: br.BaseSHA, HeadSHA: head, Worktree: br.Worktree}); err != nil {
					t.Fatal(err)
				}
				status := store.TaskVerified
				if c.landed {
					status = store.TaskLanded
				}
				storetest.SetStatus(t, o.Store, id, status)
				if _, err := o.Store.DB().Exec(`INSERT INTO deps (task_id, depends_on) VALUES ('t1', ?)`, id); err != nil {
					t.Fatal(err)
				}
			}
			_, err := GateAtHead(ctx, o, tk, br, "sync")
			var fe *FlakyGateError
			if want := "flaky test TestA is fixed on main (g1); " + c.wantNext; !errors.As(err, &fe) || fe.Reason != want {
				t.Fatalf("gate = %v, want %q", err, want)
			}
		})
	}
}
