package doctor

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// uncoveredRepo is an initialised repository whose store holds an approved goal with one
// pending task; it returns the paths and the goal id.
func uncoveredRepo(t *testing.T) (project.Paths, string) {
	t.Helper()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "true"`)
	ctx := context.Background()
	s, err := store.Open(ctx, p.DB, store.Options{Repo: store.Repo{Root: p.Root}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := taskspec.Spec{ID: "a", Title: "Task a", Kind: "implement", Spec: "a", Acceptance: []string{"a"},
		Checks: []string{}, Owns: []string{"a.txt"}, DependsOn: []string{}, Size: "S"}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{spec}}); err != nil {
		t.Fatal(err)
	}
	return p, g.ID
}

// uncoveredChecks runs doctor in the repository at p and returns its uncovered checks.
func uncoveredChecks(t *testing.T, p project.Paths) []Check {
	t.Helper()
	var out []Check
	for _, c := range Run(context.Background(), fakeEnv{tools: goodTools}.opts(p.Root)).Checks {
		if c.Name == "uncovered" {
			out = append(out, c)
		}
	}
	return out
}

func TestDoctorUncoveredWarnsForGoalWithUnfinishedWorkAndNoRun(t *testing.T) {
	t.Parallel()
	p, g := uncoveredRepo(t)
	got := uncoveredChecks(t, p)
	if len(got) != 1 || got[0].Status != Warn || !strings.Contains(got[0].Detail, "goal "+g) ||
		!strings.Contains(got[0].Detail, "mill run "+g+" --retry-blocked") {
		t.Fatalf("uncovered = %+v, want one warning naming %s and mill run %s --retry-blocked", got, g, g)
	}
}

func TestDoctorUncoveredOKWhenLiveRunCoversGoal(t *testing.T) {
	// Not parallel: the run lock is held by this process for the test's length.
	p, g := uncoveredRepo(t)
	l, err := runlock.AcquireScoped(p.RunLock, runlock.Scope{Goal: g})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Release(); err != nil {
			t.Error(err)
		}
	})
	got := uncoveredChecks(t, p)
	if len(got) != 1 || got[0].Status != OK {
		t.Fatalf("uncovered = %+v, want one OK check while a live run covers %s", got, g)
	}
}

func TestDoctorUncoveredWarnsWhenRunCoversAnotherGoal(t *testing.T) {
	p, g := uncoveredRepo(t)
	l, err := runlock.AcquireScoped(p.RunLock, runlock.Scope{Goal: "g999"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Release(); err != nil {
			t.Error(err)
		}
	})
	got := uncoveredChecks(t, p)
	if len(got) != 1 || got[0].Status != Warn || !strings.Contains(got[0].Detail, "mill run "+g+" --retry-blocked") {
		t.Fatalf("uncovered = %+v, want a warning: the live run covers another goal", got)
	}
}

func TestDoctorUncoveredOKWithoutUnfinishedWork(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "true"`)
	got := uncoveredChecks(t, p)
	if len(got) != 1 || got[0].Status != OK {
		t.Fatalf("uncovered = %+v, want one OK check for a store without goals", got)
	}
}
