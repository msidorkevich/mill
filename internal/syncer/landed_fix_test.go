package syncer

import (
	"bytes"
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

// A sync gate that hits a flaky test whose fix landed holds the task, and the next sync moves
// it: b onto its parent a, which holds the fix by then.
func TestLandedFixIsReachedByTheNextSync(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := stackedGoal(t, false)
	out := &bytes.Buffer{}
	o.Out = out
	marker := filepath.Join(t.TempDir(), "marker")
	o.Cfg.GateRerun = true
	o.Cfg.CheckCmd = fmt.Sprintf("[ -f %q ] || { touch %q; echo '--- FAIL: TestX (0.00s)'; exit 1; }", marker, marker)
	a, err := o.Store.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	git(t, o.Paths.Root, "commit", "-q", "--allow-empty", "-m", "fix")
	fix := git(t, o.Paths.Root, "rev-parse", "HEAD")
	landedFix(t, o.Store, fix, "TestX")
	git(t, a.Worktree, "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-edit", fix)
	a.HeadSHA = git(t, a.Worktree, "rev-parse", "HEAD")
	a.GateSHA = a.HeadSHA
	if err := o.Store.SetBranchHead(ctx, a); err != nil {
		t.Fatal(err)
	}
	tk, err := o.Store.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	b, err := o.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	_, err = publish.GateAtHead(ctx, publish.Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, Host: o.Host, TaskID: "g1/b"}, tk, b, "sync")
	var fe *publish.FlakyGateError
	if !errors.As(err, &fe) || !strings.HasSuffix(fe.Reason, "is fixed on main (g2); the next sync moves this task onto it") {
		t.Fatalf("gate = %v, want it flaky with a landed fix", err)
	}
	if err := fe.Hold(ctx, o.Store, store.TaskVerified); err != nil {
		t.Fatal(err)
	}
	if _, err := Sync(ctx, o); err != nil {
		t.Fatal(err)
	}
	if tk, err = o.Store.GetTask(ctx, "g1/b"); err != nil || tk.Status != store.TaskVerified {
		t.Errorf("g1/b = %s (%s), %v; want verified\n%s", tk.Status, tk.Reason, err, out)
	}
	if b, err = o.Store.GetBranch(ctx, "g1/b"); err != nil {
		t.Fatal(err)
	}
	git(t, b.Worktree, "merge-base", "--is-ancestor", fix, b.HeadSHA)
	if goals, err := o.Store.ListGoals(ctx); err != nil || len(goals) != 2 {
		t.Errorf("goals = %+v, %v; want no new one", goals, err)
	}
}
