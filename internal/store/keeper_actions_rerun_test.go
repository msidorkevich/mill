package store

import (
	"context"
	"reflect"
	"testing"
)

func TestRecentKeeperActionsReportsCIRerunWithShaFailedTestsAndReason(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	g := env.goals[0]
	a := TaskID(g, "a")
	unreachable := env.event(t, "ci-rerun", g, a, CIRerunData{Seq: 1, SHA: "s2", Failed: []string{"e2e"}, Reason: CIRerunReasonUnreachable})
	flaky := env.event(t, "ci-rerun", g, a, CIRerunData{Seq: 2, SHA: "s3", Failed: []string{"unit", "lint"}, Reason: CIRerunReasonKnownFlaky})
	nothing := env.event(t, "ci-rerun", g, a, CIRerunData{Seq: 3, SHA: "s4", Reason: CIRerunReasonFixNothing})
	got, err := env.s.RecentKeeperActions(context.Background(), g, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []KeeperAction{
		{At: nothing, Kind: KeeperActionCIRerun, TaskID: a, Detail: "s4", Reason: CIRerunReasonFixNothing},
		{At: flaky, Kind: KeeperActionCIRerun, TaskID: a, Detail: "s3", Checks: []string{"unit", "lint"}, Reason: CIRerunReasonKnownFlaky},
		{At: unreachable, Kind: KeeperActionCIRerun, TaskID: a, Detail: "s2", Checks: []string{"e2e"}, Reason: CIRerunReasonUnreachable},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("actions:\n got %+v\nwant %+v", got, want)
	}
}

func TestRecentKeeperActionsCIRerunWithoutReasonHasNoReason(t *testing.T) {
	t.Parallel()
	env := kaSeed(t)
	g := env.goals[0]
	a := TaskID(g, "a")
	at := env.event(t, "ci-rerun", g, a, CIRerunData{Seq: 1, SHA: "s1", Failed: []string{"unit"}})
	got, err := env.s.RecentKeeperActions(context.Background(), g, 10)
	if err != nil {
		t.Fatal(err)
	}
	want := []KeeperAction{{At: at, Kind: KeeperActionCIRerun, TaskID: a, Detail: "s1", Checks: []string{"unit"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("actions:\n got %+v\nwant %+v", got, want)
	}
}
