package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/publish"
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

// The gate that hits a flaky test fixed on the base holds the task; the next pass moves it.
func TestLandedFixIsReachedByTheNextPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	marker := filepath.Join(t.TempDir(), "marker")
	e := setup(t, fmt.Sprintf("[ -f %q ] || { touch %q; echo '--- FAIL: TestX (0.00s)'; exit 1; }", marker, marker), nil)
	e.o.Pipeline.Cfg.GateRerun = true
	e.o.Cfg.GateRerun = true
	fix := e.moveMain(t, "fix.txt", "fix\n")
	landedFix(t, e.o.Store, fix, "TestX")
	if _, err := e.o.Store.DB().Exec(`UPDATE branches SET gate_sha = ''`); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveTask(ctx, taskID, 1); err != nil {
		t.Fatal(err)
	}
	_, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	var re *publish.RefusedError
	if !errors.As(err, &re) || re.Held == nil || !strings.HasSuffix(re.Held.Reason, "flaky test TestX is fixed on main (g2); the next sync moves this task onto it") {
		t.Fatalf("publish = %v, want it held", err)
	}
	e.pass(t)
	tk := fixApproveTask(t, e)
	if (tk.Status != store.TaskVerified && tk.Status != store.TaskPublished) || !tk.Approved {
		t.Errorf("task = %s approved=%v (%s)\n%s", tk.Status, tk.Approved, tk.Reason, e.out)
	}
	git(t, e.wt, "merge-base", "--is-ancestor", fix, "HEAD")
	if goals, err := e.o.Store.ListGoals(ctx); err != nil || len(goals) != 2 {
		t.Errorf("goals = %+v, %v; want no new one", goals, err)
	}
}
