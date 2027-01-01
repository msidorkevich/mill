package blockclear

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

type fake struct {
	task, goal, tipErr bool
	err                error
	tip                string
	ci                 bool
}

func (f fake) TaskLanded(string) (bool, error) { return f.task, f.err }
func (f fake) GoalLanded(string) (bool, error) { return f.goal, f.err }
func (f fake) Reachable(context.Context) error { return f.err }
func (f fake) BaseTip(context.Context, string) (string, error) {
	return f.tip, f.err
}
func (f fake) CIGreen(context.Context, string, string) (bool, error) { return f.ci, f.err }
func (f fake) HostWorks(context.Context) error                       { return f.err }

func TestHoldsEachKind(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	cases := []struct {
		name string
		c    store.BlockClear
		p    fake
		want bool
	}{
		{"task landed", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g/a"}, fake{task: true}, true},
		{"task not landed", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g/a"}, fake{}, false},
		{"goal landed", store.BlockClear{Kind: store.ClearGoalLands, Ref: "g1"}, fake{goal: true}, true},
		{"goal not landed", store.BlockClear{Kind: store.ClearGoalLands, Ref: "g1"}, fake{task: true}, false},
		{"reachable", store.BlockClear{Kind: store.ClearReachable}, fake{}, true},
		{"base same", store.BlockClear{Kind: store.ClearBaseMoved, Ref: "aaa"}, fake{tip: "aaa"}, false},
		{"base moved", store.BlockClear{Kind: store.ClearBaseMoved, Ref: "aaa"}, fake{tip: "bbb"}, true},
		{"host works", store.BlockClear{Kind: store.ClearHostWorks}, fake{}, true},
		{"slept", store.BlockClear{Kind: store.ClearSlept}, fake{}, true},
		{"ci green", store.BlockClear{Kind: store.ClearCIGreen, Ref: "abc"}, fake{ci: true}, true},
		{"ci not green", store.BlockClear{Kind: store.ClearCIGreen, Ref: "abc"}, fake{}, false},
		{"operator", store.BlockClear{Kind: store.ClearOperator}, fake{task: true, goal: true}, false},
	}
	for _, tc := range cases {
		got, err := Holds(ctx, "g/t", tc.c, tc.p)
		if err != nil || got != tc.want {
			t.Errorf("%s: Holds = %v, %v; want %v, nil", tc.name, got, err, tc.want)
		}
	}
	for _, k := range []string{store.ClearTaskLands, store.ClearGoalLands, store.ClearReachable, store.ClearBaseMoved, store.ClearHostWorks, store.ClearCIGreen} {
		got, err := Holds(ctx, "g/t", store.BlockClear{Kind: k, Ref: "x"}, fake{err: boom, task: true, goal: true, tip: "y", ci: true})
		if !errors.Is(err, boom) || got {
			t.Errorf("%s: a probe error gave %v, %v; want false and the error", k, got, err)
		}
	}
	if got, err := Holds(ctx, "g/t", store.BlockClear{Kind: "nonsense"}, fake{}); err == nil || got {
		t.Errorf("unknown kind gave %v, %v; want an error", got, err)
	}
}

func blockedRestack(reason string) store.Task {
	return store.Task{Status: store.TaskBlocked, Reason: reason, RestackBlockedFrom: store.TaskVerified}
}

func TestOfRecordedConditionWins(t *testing.T) {
	want := store.BlockClear{Kind: store.ClearHostWorks, Ref: "h", Free: true}
	got := Of(store.Task{Status: store.TaskBlocked, Reason: "unreachable: x", BlockClear: &want}, store.Branch{})
	if got != want {
		t.Fatalf("Of = %+v, want %+v", got, want)
	}
}

func TestOfDerivesLegacyBlocks(t *testing.T) {
	flaky := blockedRestack("TestA: its fix is proposed as g143; merge it and mill retries this task when it lands")
	held := store.Branch{HeadSHA: "h1", FlakySHA: "h1"}
	if got := Of(flaky, held); got != (store.BlockClear{Kind: store.ClearGoalLands, Ref: "g143"}) {
		t.Errorf("flaky hold: %+v", got)
	}
	if got := Of(flaky, store.Branch{HeadSHA: "h1"}); got.Kind != store.ClearOperator {
		t.Errorf("restack block that is not held: %+v, want operator", got)
	}
	moved := store.Task{Status: store.TaskBlocked, PublishBlocked: 1, PublishBlockCause: store.PublishBlockBaseMoved}
	if got := Of(moved, store.Branch{BaseSHA: "tip1"}); got != (store.BlockClear{Kind: store.ClearBaseMoved, Ref: "tip1"}) {
		t.Errorf("base moved: %+v", got)
	}
	unreach := store.Task{Status: store.TaskBlocked, Reason: "unreachable: ENOTFOUND; mill resumes"}
	if got := Of(unreach, store.Branch{}); got.Kind != store.ClearReachable {
		t.Errorf("unreachable: %+v", got)
	}
}

func TestOfNothingDerivableIsOperator(t *testing.T) {
	got := Of(store.Task{Status: store.TaskBlocked, Reason: "the gate failed"}, store.Branch{})
	if got.Kind != store.ClearOperator {
		t.Fatalf("Of = %+v, want operator", got)
	}
	if d := Describe(got); d != "waits for the operator" {
		t.Errorf("Describe = %q", d)
	}
}

func TestDescribeEveryKindNamesItsRef(t *testing.T) {
	for _, c := range []store.BlockClear{
		{Kind: store.ClearTaskLands, Ref: "g143/a"},
		{Kind: store.ClearGoalLands, Ref: "g143"},
		{Kind: store.ClearBaseMoved, Ref: "abc123"},
		{Kind: store.ClearCIGreen, Ref: "abc12345"},
	} {
		if d := Describe(c); !strings.Contains(d, c.Ref) {
			t.Errorf("Describe(%+v) = %q, want it to name %s", c, d, c.Ref)
		}
	}
	for _, k := range []string{store.ClearReachable, store.ClearHostWorks, store.ClearSlept, store.ClearOperator} {
		if Describe(store.BlockClear{Kind: k}) == "" {
			t.Errorf("Describe(%s) is empty", k)
		}
	}
	if d := Describe(store.BlockClear{Kind: store.ClearReachable}); d != "clears when the API and origin are reachable" {
		t.Errorf("reachable: %q", d)
	}
}

func TestDescribeSelfClearingMatchesKinds(t *testing.T) {
	for k, want := range map[string]bool{
		store.ClearTaskLands: true, store.ClearGoalLands: true, store.ClearReachable: true,
		store.ClearBaseMoved: true, store.ClearHostWorks: true, store.ClearSlept: true, store.ClearCIGreen: true,
		store.ClearOperator: false,
	} {
		if SelfClearing(store.BlockClear{Kind: k}) != want {
			t.Errorf("SelfClearing(%s) != %v", k, want)
		}
	}
}

func TestBudgetBlockNeedsOperator(t *testing.T) {
	c := store.BlockClear{Kind: store.ClearBudget, Ref: "g1/a"}
	got, err := Holds(context.Background(), "g1/a", c, fake{task: true, goal: true, ci: true})
	if err != nil || got {
		t.Errorf("Holds = %v, %v; want false, nil", got, err)
	}
	if SelfClearing(c) {
		t.Error("SelfClearing = true, want false")
	}
	if d := Describe(c); d != "waits for its budget" {
		t.Errorf("Describe = %q", d)
	}
}

func TestDescribeCIGreenNamesShortSHA(t *testing.T) {
	d := Describe(store.BlockClear{Kind: store.ClearCIGreen, Ref: "0123456789abcdef"})
	if d != "clears when CI at 01234567 passes" {
		t.Errorf("Describe = %q", d)
	}
}
