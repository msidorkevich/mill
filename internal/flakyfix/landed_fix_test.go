package flakyfix

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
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

// landedFixRepo is a repository whose main holds a landed fix that branch work lacks.
func landedFixRepo(t *testing.T) (dir, fix, work string) {
	t.Helper()
	dir = t.TempDir()
	ctx := context.Background()
	commit := func(name string) string {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		sha, err := gitx.CommitAll(ctx, dir, name)
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	git := func(args ...string) {
		if _, err := gitx.Run(ctx, dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q", "-b", "main")
	commit("base")
	git("branch", "work")
	fix = commit("fix")
	git("checkout", "-q", "work")
	return dir, fix, commit("work")
}

func landedFixPropose(t *testing.T, s *store.Store, dir, head string, tests ...string) Proposal {
	t.Helper()
	p, err := Propose(context.Background(), s, flakyGoalConfig(nil), Seen{TaskID: "t1", Where: "attempt 1", Runs: []gate.FlakyRun{flakyGoalRun(tests...)}, Dir: dir, Head: head})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLandedFixTheBranchLacksCreatesNoGoal(t *testing.T) {
	t.Parallel()
	dir, fix, work := landedFixRepo(t)
	s := flakyGoalNewStore(t)
	id := landedFix(t, s, fix, "TestA")
	p := landedFixPropose(t, s, dir, work, "TestA/sub")
	if !p.AllLanded() || p.New != "" || !reflect.DeepEqual(p.Landed, []string{id}) {
		t.Fatalf("proposal = %+v, want only the landed goal %s", p, id)
	}
	if got, want := p.LandedReason([]gate.FlakyRun{flakyGoalRun("TestA/sub")}, "main", "moving onto it"), "flaky test TestA is fixed on main (g1); moving onto it"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	mixed := landedFixPropose(t, s, dir, work, "TestA", "TestB")
	if mixed.AllLanded() || mixed.New != "g2" || !reflect.DeepEqual(mixed.Goals, []string{"g2"}) || mixed.Title != "Fix the flaky test TestB" {
		t.Fatalf("mixed proposal = %+v, want a goal for TestB only", mixed)
	}
	if got, want := mixed.BlockReason([]gate.FlakyRun{flakyGoalRun("TestA", "TestB")}), "flaky test TestB: its fix is proposed as g2; merge it and mill retries this task when it lands"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
}

func TestLandedFixThatDoesNotCountGetsANewGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, fix, work := landedFixRepo(t)
	for name, c := range map[string]struct {
		commit, head string
		prepare      func(t *testing.T, s *store.Store)
	}{
		"the branch holds it":  {fix, fix, nil},
		"git lacks the commit": {"1234567890123456789012345678901234567890", work, nil},
		"its task was dropped": {fix, work, func(t *testing.T, s *store.Store) {
			if _, err := s.DB().Exec(`UPDATE tasks SET status = 'dropped' WHERE id = 'g1/fix'`); err != nil {
				t.Fatal(err)
			}
		}},
		"the task was moved onto it before": {fix, work, func(t *testing.T, s *store.Store) {
			if _, err := s.AppendEvent(ctx, "gate-flaky-blocked", "", "t1", store.GateFlakyBlockedData{Landed: []string{"g1"}}); err != nil {
				t.Fatal(err)
			}
		}},
		"a newer one is open": {fix, work, func(t *testing.T, s *store.Store) {
			landedFixPropose(t, s, dir, "", "TestA")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := flakyGoalNewStore(t)
			landedFix(t, s, c.commit, "TestA")
			if c.prepare != nil {
				c.prepare(t, s)
			}
			if p := landedFixPropose(t, s, dir, c.head, "TestA"); len(p.Landed) != 0 || !reflect.DeepEqual(p.Goals, []string{"g2"}) {
				t.Errorf("proposal = %+v, want the goal g2", p)
			}
		})
	}
}

func TestLandedFixIsTheNewestOneOfATest(t *testing.T) {
	t.Parallel()
	dir, fix, work := landedFixRepo(t)
	s := flakyGoalNewStore(t)
	landedFix(t, s, work, "TestA")
	newest := landedFix(t, s, fix, "TestA")
	if p := landedFixPropose(t, s, dir, work, "TestA"); !reflect.DeepEqual(p.Landed, []string{newest}) {
		t.Errorf("proposal = %+v, want the landed goal %s", p, newest)
	}
}
