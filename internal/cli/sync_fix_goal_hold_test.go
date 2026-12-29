package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// fghFlakyCmd is the command the open fix goal fixes.
// fghTask is the task whose sync gate runs: g2/b, restacked once its parent g2/a is merged.
const fghTask = "g2/b"

const fghFlakyCmd = "make lint-workflows"

// fghRepo is chainPublished with both tasks published, an open flaky-fix goal for
// fghFlakyCmd, the base branch moved on the remote (so that the next sync restacks g2/a and
// gates it) and a check_cmd `make <target>` whose Makefile, merged into main by the forge, fails
// while the returned marker is absent. Held tasks are named by the command that failed, so the
// check_cmd is the very command the fix goal fixes when target is lint-workflows.
func fghRepo(t *testing.T, target string) (root string, s *store.Store, goal, marker string) {
	t.Helper()
	ctx := context.Background()
	root, bare := chainPublished(t, true)
	marker = filepath.Join(t.TempDir(), "marker")

	paths := project.PathsAt(root)
	s, err := store.Open(ctx, paths.DB, store.Options{Repo: store.Repo{Root: root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AutoApproveFlakyFix = false

	run1 := gate.FlakyRun{Cmd: fghFlakyCmd, LogPath: "/runs/g2/a/gate-1.log", Tail: "boom"}
	seq, err := s.AppendEvent(ctx, "gate-flaky", "", fghTask, store.GateFlakyData{Attempt: 1, Commands: []string{fghFlakyCmd}, Tests: map[string][]string{}})
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	p, err := flakyfix.Propose(ctx, s, cfg, flakyfix.Seen{TaskID: fghTask, Where: "the sync gate", EventSeq: seq,
		Runs: []gate.FlakyRun{run1}, Dir: root, Head: br.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if p.New == "" {
		t.Fatalf("Propose created no fix goal: %+v", p)
	}
	goal = p.New
	g, err := s.GetGoal(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	var pl plan.Plan
	if err := json.Unmarshal(g.Plan, &pl); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, goal, pl); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	gateCmd := strings.Replace(string(data), `check_cmd = "true"`, "check_cmd = "+fmt.Sprintf("%q", "make "+target), 1)
	if gateCmd == string(data) {
		t.Fatalf("config has no check_cmd to replace:\n%s", data)
	}
	if err := os.WriteFile(paths.Config, []byte(gateCmd), 0o644); err != nil {
		t.Fatal(err)
	}

	f := forge(t, bare)
	forgeCommit(t, f, "Makefile", target+":\n\t@[ -f "+marker+" ]\n", "main: Makefile")
	gitC(t, f, "fetch", "-q", "origin")
	gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g2/a", "origin/review/g2/a")
	gitC(t, f, "push", "-q", "origin", "main")
	return root, s, goal, marker
}

// fghLandGoal marks every task of the fix goal and the goal itself as landed.
func fghLandGoal(t *testing.T, s *store.Store, goal string) {
	t.Helper()
	ctx := context.Background()
	storetest.SetStatus(t, s, goal+"/"+flakyfix.TaskID, store.TaskLanded)
	if err := s.SetGoalStatus(ctx, goal, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-landed", goal, goal+"/"+flakyfix.TaskID, map[string]string{"commit": "abc", "method": "squash"}); err != nil {
		t.Fatal(err)
	}
}

func TestSyncGateFailureCoveredByFixGoalIsHeldAndRetriedWhenItLands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, s, goal, marker := fghRepo(t, "lint-workflows")

	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("first sync: %+v", r)
	}
	tk, err := s.GetTask(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !claimwork.FlakyHeld(tk, br) {
		t.Fatalf("%s = %s (%s), want blocked as a flaky hold: %+v", fghTask, tk.Status, tk.Reason, r)
	}
	if want := "open goal " + goal + " fixes"; !strings.Contains(tk.Reason, want) || !strings.Contains(tk.Reason, "mill retries this task when "+goal+" lands") {
		t.Errorf("reason = %q, want it to name %s and say mill retries the task when it lands", tk.Reason, goal)
	}
	names, goals, err := s.FlakyHeldFor(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 || names[0].Name != fghFlakyCmd || len(goals) != 1 || goals[0] != goal {
		t.Errorf("held for %v by goals %v, want %s by [%s]", names, goals, fghFlakyCmd, goal)
	}

	// Still open: another sync leaves the hold alone.
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("second sync: %+v", r)
	}
	if tk, _ = s.GetTask(ctx, fghTask); tk.Status != store.TaskBlocked {
		t.Fatalf("%s = %s (%s) while %s is open, want it still held", fghTask, tk.Status, tk.Reason, goal)
	}

	fghLandGoal(t, s, goal)
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r = run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, fghTask+": its flaky fix "+goal+" landed; retried") {
		t.Fatalf("third sync: %+v", r)
	}
	if tk, err = s.GetTask(ctx, fghTask); err != nil || tk.Status == store.TaskBlocked || tk.Reason != "" {
		t.Errorf("%s = %s (%s), %v; want it retried and no longer blocked\n%s", fghTask, tk.Status, tk.Reason, err, r.stdout)
	}
	if br, err = s.GetBranch(ctx, fghTask); err != nil || claimwork.FlakyHeld(tk, br) {
		t.Errorf("branch = %+v, %v; want no flaky hold left", br, err)
	}
}

func TestSyncGateFailureNotCoveredByAnyFixGoalBlocksTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, s, goal, _ := fghRepo(t, "other-target")

	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	tk, err := s.GetTask(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(ctx, fghTask)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || claimwork.FlakyHeld(tk, br) {
		t.Fatalf("%s = %s (%s), want blocked waiting for the operator, not held: %+v", fghTask, tk.Status, tk.Reason, r)
	}
	if strings.Contains(tk.Reason, "open goal") || !strings.Contains(tk.Reason, "gate failed") {
		t.Errorf("reason = %q, want the failed gate without a fix goal", tk.Reason)
	}
	if names, _, err := s.FlakyHeldFor(ctx, fghTask); err != nil || len(names) != 0 {
		t.Errorf("held for %v, %v; want no flake", names, err)
	}

	// The goal landing does not retry a task it never covered.
	fghLandGoal(t, s, goal)
	if r := run(t, root, nil, "sync"); r.code != ExitOK {
		t.Fatalf("second sync: %+v", r)
	}
	if tk, _ = s.GetTask(ctx, fghTask); tk.Status != store.TaskBlocked {
		t.Errorf("%s = %s (%s), want it still blocked", fghTask, tk.Status, tk.Reason)
	}
}
