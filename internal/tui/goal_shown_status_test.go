package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tgsRig is a dashboard over a temporary store whose goal g1 has tasks a and b.
type tgsRig struct {
	s     *store.Store
	paths project.Paths
}

func tgsOpen(t *testing.T, goalStatus string) *tgsRig {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Repo:       store.Repo{Root: root},
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "Shown", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "Shown", Tasks: []taskspec.Spec{spec("a"), spec("b")}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	if goalStatus != store.GoalApproved {
		if err := s.SetGoalStatus(ctx, g.ID, goalStatus, ""); err != nil {
			t.Fatal(err)
		}
	}
	return &tgsRig{s: s, paths: paths}
}

// goalLine returns the Goals pane line of g1, read afresh.
func (r *tgsRig) goalLine(t *testing.T) string {
	t.Helper()
	opts := dashOptions(t, r.s)
	opts.Paths = r.paths
	m := dashModel(t, opts, 240)
	lines := dashLines(m)
	i := dashLineWith(lines, "g1 ", "Shown")
	if i < 0 {
		t.Fatalf("no goal row:\n%s", screen(m))
	}
	return lines[i]
}

func tgsWant(t *testing.T, line, status string, not ...string) {
	t.Helper()
	if !strings.Contains(line, " "+status+" ") {
		t.Errorf("goal row shows no %q status: %q", status, line)
	}
	for _, n := range not {
		if strings.Contains(line, " "+n+" ") {
			t.Errorf("goal row shows %q: %q", n, line)
		}
	}
}

func TestTuiGoalShownStatusRunningUnderLiveClaim(t *testing.T) {
	r := tgsOpen(t, store.GoalApproved)
	if err := r.s.ClaimTasks(context.Background(), store.NewClaimer("run"), []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	tgsWant(t, r.goalLine(t), "running", "approved")
}

func TestTuiGoalShownStatusApprovedOnceBlockIsCleared(t *testing.T) {
	r := tgsOpen(t, store.GoalBlocked)
	storetest.SetStatus(t, r.s, "g1/a", store.TaskBlocked)
	tgsWant(t, r.goalLine(t), "blocked")
	storetest.SetStatus(t, r.s, "g1/a", store.TaskPending)
	tgsWant(t, r.goalLine(t), "approved", "blocked")
}

func TestTuiGoalShownStatusBlockedWithBlockedTaskAndNoLiveWork(t *testing.T) {
	r := tgsOpen(t, store.GoalApproved)
	storetest.SetStatus(t, r.s, "g1/a", store.TaskBlocked)
	tgsWant(t, r.goalLine(t), "blocked", "approved")
}

func TestTuiGoalShownStatusRunningWhenServedByRunWaitingOnCI(t *testing.T) {
	r := tgsOpen(t, store.GoalApproved)
	storetest.SetStatus(t, r.s, "g1/a", store.TaskVerified)
	storetest.SetStatus(t, r.s, "g1/b", store.TaskVerified)
	tgsWant(t, r.goalLine(t), "approved", "running")
	l, err := runlock.AcquireScoped(r.paths.RunLock, runlock.Scope{Goal: "g1", Started: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Release() })
	tgsWant(t, r.goalLine(t), "running", "approved")
}
