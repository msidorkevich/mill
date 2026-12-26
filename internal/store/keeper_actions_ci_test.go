package store

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestRecentKeeperActionsReportsRedCIStaleBaseAndFailedFix(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	ctx := context.Background()
	a := TaskID(env.goals[0], "a")
	g := env.goals[0]
	checks := []map[string]string{{"name": "unit", "state": "failure"}, {"name": "lint", "state": "success"}, {"name": "e2e", "state": "failure"}}
	env.event(t, "ci-status", g, a, map[string]any{"sha": "s0", "state": "success", "checks": checks})
	env.event(t, "ci-status", g, a, map[string]any{"sha": "s1", "state": "pending", "checks": checks})
	t2 := env.event(t, "ci-status", g, a, map[string]any{"sha": "s2", "state": "failure", "checks": checks})
	t3 := env.event(t, "ci-stale-base", g, a, map[string]any{"seq": 1, "sha": "s2", "target": "tip"})
	id, _ := kwQueue(t, env.s, KeeperWorkCIFix, a, env.clock)
	kwStart(t, env.s, id, "w", env.clock)
	end := env.clock.Add(time.Hour)
	if err := env.s.FinishKeeperWork(ctx, id, KeeperWorkFailed, "no fix found", end); err != nil {
		t.Fatal(err)
	}
	got, err := env.s.RecentKeeperActions(ctx, g, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []KeeperAction{
		{At: end, Kind: "ci-fix-failed", TaskID: a, Detail: "no fix found"},
		{At: t3, Kind: "ci-stale-base", TaskID: a, Detail: "tip"},
		{At: t2, Kind: "ci-red", TaskID: a, Detail: "s2", Checks: []string{"unit", "e2e"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	limited, err := env.s.RecentKeeperActions(ctx, g, 2)
	if err != nil || !reflect.DeepEqual(limited, want[:2]) {
		t.Fatalf("limit 2: %+v, %v; want %+v", limited, err, want[:2])
	}
}

func TestRecentKeeperActionsCorruptCIChecksNamesTheEvent(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	a := TaskID(env.goals[0], "a")
	env.event(t, "ci-status", env.goals[0], a, map[string]any{"sha": "s", "state": "failure", "checks": "oops"})
	_, err := env.s.RecentKeeperActions(context.Background(), env.goals[0], 10)
	if err == nil || !strings.Contains(err.Error(), "corrupt ci-status event") {
		t.Fatalf("err = %v, want one naming the corrupt ci-status event", err)
	}
}
