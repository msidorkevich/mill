package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// keepGoingFanInGoal adds a goal with verified tasks a, b and fan-in c on both, then moves b,
// so that a sync restacks c. It returns the goal's id and b's new head.
func keepGoingFanInGoal(t *testing.T, o Options) (goal, bHead string) {
	t.Helper()
	ctx := context.Background()
	s, root := o.Store, o.Paths.Root
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "fan", Tasks: []taskspec.Spec{spec("a"), spec("b"), spec("c", "a", "b")}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "fan", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	base := git(t, root, "rev-parse", "HEAD")
	dir := t.TempDir()
	name := func(l string) string { return "mill/" + g.ID + "/" + l }
	wt := func(l string) string { return filepath.Join(dir, l) }
	save := func(l, baseName, baseSHA, start, head string) {
		id := store.TaskID(g.ID, l)
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name(l), Base: baseName, BaseSHA: baseSHA, StartSHA: start,
			HeadSHA: head, GateSHA: head, Worktree: wt(l)}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskVerified)
	}
	git(t, root, "worktree", "add", "-q", "-b", name("a"), wt("a"), base)
	save("a", "main", base, base, writeCommit(t, wt("a"), g.ID+"a.txt", "a"))
	git(t, root, "worktree", "add", "-q", "-b", name("b"), wt("b"), base)
	bOld := writeCommit(t, wt("b"), g.ID+"b.txt", "b")
	git(t, root, "worktree", "add", "-q", "-b", name("c"), wt("c"), bOld)
	git(t, wt("c"), "merge", "-q", "--no-ff", "-m", "merge a", name("a"))
	start := git(t, wt("c"), "rev-parse", "HEAD")
	save("c", name("b"), bOld, start, writeCommit(t, wt("c"), g.ID+"c.txt", "c"))
	bHead = writeCommit(t, wt("b"), g.ID+"b2.txt", "more b")
	save("b", "main", base, base, bHead)
	return g.ID, bHead
}

// keepGoingBadPlan replaces goal's plan with one that cannot be read.
func keepGoingBadPlan(t *testing.T, s *store.Store, goal string) {
	t.Helper()
	ctx := context.Background()
	g, err := s.GetGoal(ctx, goal)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, goal, store.GoalDraft, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateGoalPlan(ctx, goal, json.RawMessage("{broken")); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, goal, g.Status, ""); err != nil {
		t.Fatal(err)
	}
}

func TestFanInWithAnUnreadablePlanDoesNotStopOthers(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	ctx := context.Background()
	bad, _ := keepGoingFanInGoal(t, o)
	good, goodB := keepGoingFanInGoal(t, o)
	keepGoingBadPlan(t, o.Store, bad)
	before, _ := o.Store.GetBranch(ctx, bad+"/c")
	var out bytes.Buffer
	o.Out = &out

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restacked) != 1 || res.Restacked[0].TaskID != good+"/c" {
		t.Errorf("restacked = %+v, want only %s/c", res.Restacked, good)
	}
	br, _ := o.Store.GetBranch(ctx, good+"/c")
	if in, err := gitx.IsAncestor(ctx, o.Paths.Root, goodB, br.HeadSHA); err != nil || !in {
		t.Errorf("%s/c is not on its moved dependency (%v)", good, err)
	}
	if n := strings.Count(out.String(), "goal "+bad+" has an unreadable plan"); n != 1 {
		t.Errorf("the bad goal is named %d times, want 1:\n%s", n, &out)
	}
	if len(res.Skipped) != 1 || res.Skipped[0].TaskID != bad+"/c" {
		t.Errorf("skipped = %+v, want %s/c", res.Skipped, bad)
	}
	if after, _ := o.Store.GetBranch(ctx, bad+"/c"); after.HeadSHA != before.HeadSHA {
		t.Errorf("%s/c moved", bad)
	}
}

func TestFanInThatNeedsNoPlanDoesNotReadIt(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	ctx := context.Background()
	git(t, o.Paths.Root, "fetch", "-q", "origin")
	goal, _ := keepGoingFanInGoal(t, o)
	keepGoingBadPlan(t, o.Store, goal)
	c, err := o.Store.GetTask(ctx, goal+"/c")
	if err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, goal+"/a", store.TaskBlocked)
	if tg, err := fanin.Plan(ctx, o.Store, o.Cfg, o.Paths.Root, c); err != nil || tg.Wait == "" {
		t.Errorf("with a blocked dependency: target %+v, err %v; want a wait", tg, err)
	}
	storetest.SetStatus(t, o.Store, goal+"/a", store.TaskLanded)
	storetest.SetStatus(t, o.Store, goal+"/b", store.TaskLanded)
	tg, err := fanin.Plan(ctx, o.Store, o.Cfg, o.Paths.Root, c)
	if err != nil || !tg.Landed || tg.Base != o.Cfg.BaseBranch {
		t.Fatalf("with every dependency landed: target %+v, err %v; want the base branch", tg, err)
	}
	br, _ := o.Store.GetBranch(ctx, goal+"/c")
	if moved, err := tg.Moved(ctx, o.Paths.Root, br); err != nil || !moved {
		t.Errorf("moved = %v, %v; want a restack off the landed dependencies", moved, err)
	}
}

func TestSyncReportsAFailingCIPollOnceAndKeepsTheChanges(t *testing.T) {
	t.Parallel()
	e := ciPollSetup(t)
	ctx := context.Background()
	if _, err := e.o.Store.AppendEvent(ctx, cistatus.Event, "g1", "g1/a", "corrupt"); err != nil {
		t.Fatal(err)
	}
	e.ciPollScript(t, "g1/b", "success", "")
	res, _ := e.ciPollSync(t)
	if len(res.CI) != 1 || res.CI[0].TaskID != "g1/b" {
		t.Errorf("ci = %+v, want g1/b's change", res.CI)
	}
	if n := strings.Count(e.errOut.String(), "corrupt "+cistatus.Event); n != 1 {
		t.Errorf("the failure is reported %d times, want 1:\n%s", n, &e.errOut)
	}
}
