package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

type keeperActionsEnv struct {
	s     *Store
	goals []string
	clock time.Time
}

// kaSeed approves two goals with tasks a and b (goal 0) and a (goal 1) and returns a store
// whose clock advances only through env.at.
func kaSeed(t *testing.T) *keeperActionsEnv {
	t.Helper()
	ctx := context.Background()
	env := &keeperActionsEnv{clock: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)}
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Now: func() time.Time { return env.clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	env.s = s
	for i := 0; i < 2; i++ {
		ts := []taskspec.Spec{spec("a"), spec("b")}
		ts[0].DependsOn, ts[1].DependsOn = []string{}, []string{}
		if i == 1 {
			ts = ts[:1]
		}
		g, err := s.CreateGoal(ctx, "goal", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "g", Assumptions: []string{}, Tasks: ts}); err != nil {
			t.Fatal(err)
		}
		env.goals = append(env.goals, g.ID)
	}
	return env
}

// event appends an event of kind on task at the clock advanced by one minute.
func (e *keeperActionsEnv) event(t *testing.T, kind, goal, task string, data any) time.Time {
	t.Helper()
	e.clock = e.clock.Add(time.Minute)
	if _, err := e.s.AppendEvent(context.Background(), kind, goal, task, data); err != nil {
		t.Fatalf("append %s: %v", kind, err)
	}
	return e.clock
}

func (e *keeperActionsEnv) setPR(t *testing.T, task, url string) {
	t.Helper()
	if _, err := e.s.DB().Exec(`INSERT INTO branches (task_id, name, base, base_sha, pr_url, updated_at) VALUES (?, 'b', 'main', 'x', ?, ?)`,
		task, url, e.clock.Format(timeLayout)); err != nil {
		t.Fatal(err)
	}
}

func TestRecentKeeperActionsMapsEachKindNewestFirst(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	g := env.goals[0]
	a, b := TaskID(g, "a"), TaskID(g, "b")
	env.setPR(t, a, "https://forge/pr/1")
	var want []KeeperAction
	add := func(at time.Time, kind, task, pr, detail string) {
		want = append([]KeeperAction{{At: at, Kind: kind, TaskID: task, PR: pr, Detail: detail}}, want...)
	}
	add(env.event(t, "task-restacked", g, a, TaskRestackedData{Onto: "main", OntoSHA: "onto1"}), "restacked", a, "https://forge/pr/1", "onto1")
	env.event(t, "task-published", g, a, TaskPublishedData{SHA: "first"}) // first publish: not a keeper action
	add(env.event(t, "task-published", g, a, TaskPublishedData{SHA: "pub2"}), "republished", a, "https://forge/pr/1", "pub2")
	add(env.event(t, "ci-republished", g, a, CIRepublishedData{SHA: "rep3"}), "republished", a, "https://forge/pr/1", "rep3")
	add(env.event(t, "task-gate", g, a, TaskGateData{Head: "h", Reused: true}), "gate-reused", a, "https://forge/pr/1", "h")
	add(env.event(t, "gate-deferred-to-ci", g, b, GateDeferredToCIData{Head: "h", OntoSHA: "o2"}), "gate-deferred-to-ci", b, "", "o2")
	add(env.event(t, "marked-ready", g, a, MarkedReadyData{Head: "h"}), "marked-ready", a, "https://forge/pr/1", "h")
	add(env.event(t, "ci-fix-started", g, a, CIFixData{Seq: 1, SHA: "s1"}), "ci-fix-started", a, "https://forge/pr/1", "s1")
	add(env.event(t, "ci-fix-nothing", g, a, CIFixData{Seq: 1, SHA: "s1"}), "ci-fix-finished", a, "https://forge/pr/1", "s1")
	add(env.event(t, "task-landed", g, a, TaskLandedData{Method: "merge", Commit: "c1"}), "landed", a, "https://forge/pr/1", "c1")

	got, err := env.s.RecentKeeperActions(context.Background(), "", 50)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("actions:\n got %+v\nwant %+v", got, want)
	}
}

func TestRecentKeeperActionsIgnoresEventsThatAreNotKeeperActions(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	g := env.goals[0]
	a := TaskID(g, "a")
	env.event(t, "task-status", g, a, map[string]string{"status": "running"})
	env.event(t, "task-gate", g, a, TaskGateData{Head: "h"}) // not reused
	env.event(t, "task-published", g, a, TaskPublishedData{SHA: "first"})
	env.event(t, "ci-status", g, a, CIStatusData{SHA: "s", State: "success"})
	got, err := env.s.RecentKeeperActions(context.Background(), "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("got %+v, want none", got)
	}
}

func TestRecentKeeperActionsIncludesFinishedCIFixWork(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	ctx := context.Background()
	a := TaskID(env.goals[0], "a")
	id, _ := kwQueue(t, env.s, KeeperWorkCIFix, a, env.clock)
	kwStart(t, env.s, id, "w", env.clock)
	end := env.clock.Add(time.Hour)
	if err := env.s.FinishKeeperWork(ctx, id, KeeperWorkDone, "fixed", end); err != nil {
		t.Fatal(err)
	}
	got, err := env.s.RecentKeeperActions(ctx, env.goals[0], 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []KeeperAction{{At: end, Kind: "ci-fix-finished", TaskID: a}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	other, err := env.s.RecentKeeperActions(ctx, env.goals[1], 10)
	if err != nil || len(other) != 0 {
		t.Fatalf("other goal: %+v, %v; want none", other, err)
	}
}

func TestRecentKeeperActionsLimitCapsAndGoalFilters(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	ctx := context.Background()
	g0, g1 := env.goals[0], env.goals[1]
	env.event(t, "marked-ready", g0, TaskID(g0, "a"), MarkedReadyData{Head: "1"})
	env.event(t, "marked-ready", g1, TaskID(g1, "a"), MarkedReadyData{Head: "2"})
	env.event(t, "marked-ready", g0, TaskID(g0, "b"), MarkedReadyData{Head: "3"})

	got, err := env.s.RecentKeeperActions(ctx, "", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Detail != "3" || got[1].Detail != "2" {
		t.Fatalf("limit 2: %+v", got)
	}
	got, err = env.s.RecentKeeperActions(ctx, g0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Detail != "3" || got[1].Detail != "1" {
		t.Fatalf("goal %s: %+v", g0, got)
	}
}

func TestRecentKeeperActionsReadErrorSaysWhatFailed(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	g := env.goals[0]
	env.event(t, "task-landed", g, TaskID(g, "a"), "not an object")
	_, err := env.s.RecentKeeperActions(context.Background(), "", 10)
	if err == nil || !strings.Contains(err.Error(), "read recent keeper actions") || !strings.Contains(err.Error(), "task-landed") {
		t.Fatalf("corrupt event: %v", err)
	}
	env.s.Close()
	_, err = env.s.RecentKeeperActions(context.Background(), "", 10)
	if err == nil || !strings.Contains(err.Error(), "read recent keeper actions") || !strings.Contains(err.Error(), "retry") {
		t.Fatalf("closed store: %v", err)
	}
}
