package needs

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

const baseRedRoot = "/repo"

func (f *fixture) recordBaseCI(b store.BaseCI) {
	f.t.Helper()
	if _, err := f.s.RecordBaseCI(f.ctx, baseRedRoot, b); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) baseRedItems() []Item {
	f.t.Helper()
	items, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true, Root: baseRedRoot})
	if err != nil {
		f.t.Fatalf("Compute: %v", err)
	}
	var out []Item
	for _, it := range items {
		if it.Kind == KindBaseRed {
			out = append(out, it)
		}
	}
	return out
}

func redBase(head string) store.BaseCI {
	return store.BaseCI{Branch: "main", HeadSHA: head, State: store.BaseCIRed, RunURL: "https://ci.example/run/7",
		Checks: []store.BaseCICheck{
			{Name: "unit", Named: true, Tests: []store.BaseCITest{{Pkg: "internal/store", Name: "TestA"}}},
			{Name: "lint", Named: false},
		}}
}

func TestBaseRedItemNamesBranchHeadChecksTestsAndRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.recordBaseCI(redBase("0123456789abcdef"))
	got := f.baseRedItems()
	if len(got) != 1 {
		t.Fatalf("base-red items = %+v, want one", got)
	}
	it := got[0]
	if it.Key != "base-red:0123456789abcdef" || it.Info {
		t.Errorf("item = %+v, want key base-red:<head sha> and not informational", it)
	}
	for _, want := range []string{"main", "0123456", "unit", "internal/store TestA", "lint", "no test named", "https://ci.example/run/7"} {
		if !strings.Contains(it.What, want) {
			t.Errorf("What = %q, want it to contain %q", it.What, want)
		}
	}
	if strings.Contains(it.What, "0123456789") {
		t.Errorf("What = %q, want the short head only", it.What)
	}
}

func TestBaseRedItemKeyChangesWithTheHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.recordBaseCI(redBase("aaaaaaaa1"))
	first := f.baseRedItems()
	f.recordBaseCI(redBase("bbbbbbbb2"))
	second := f.baseRedItems()
	if len(first) != 1 || len(second) != 1 || first[0].Key == second[0].Key || second[0].Key != "base-red:bbbbbbbb2" {
		t.Fatalf("keys %+v then %+v, want a new key for the new head", first, second)
	}
}

func TestBaseRedItemListsTasksHeldForTheRedBase(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"}, []string{"d"}, []string{"e"})
	redWait := store.Wait{Kind: store.WaitBaseRed, Ref: "main", Head: "abc1234567", Detail: "internal/store TestA"}
	for _, id := range []string{"g1/a", "g1/b"} {
		if err := f.s.SetWait(f.ctx, id, redWait); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.s.SetWait(f.ctx, "g1/c", store.Wait{Kind: store.WaitOperator, Detail: "waits for something else"}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWait(f.ctx, "g1/d", store.Wait{Kind: store.WaitBaseRed, Ref: "main", Head: "older0000"}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.SetWaitReason(f.ctx, "g1/e", store.BaseRedWaitPrefix+"main is red"); err != nil {
		t.Fatal(err)
	}
	f.recordBaseCI(redBase("abc1234567"))
	got := f.baseRedItems()
	if len(got) != 1 || got[0].Reason != "holds 2 tasks: g1/a, g1/b" {
		t.Fatalf("items = %+v, want one listing holds 2 tasks: g1/a, g1/b", got)
	}
}

func TestBaseRedItemDoesNotHoldTasksForAnOlderHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	if err := f.s.SetWait(f.ctx, "g1/a", store.Wait{Kind: store.WaitBaseRed, Ref: "main", Head: "older0000"}); err != nil {
		t.Fatal(err)
	}
	f.recordBaseCI(redBase("abc1234567"))
	got := f.baseRedItems()
	if len(got) != 1 || got[0].Reason != "" {
		t.Fatalf("items = %+v, want one base-red item that holds no task", got)
	}
}

func TestBaseRedGreenOrMissingBaseCIYieldsNoItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	if got := f.baseRedItems(); len(got) != 0 {
		t.Fatalf("no BaseCI row: items = %+v, want none", got)
	}
	f.recordBaseCI(store.BaseCI{Branch: "main", HeadSHA: "abc1234567", State: store.BaseCIGreen})
	if got := f.baseRedItems(); len(got) != 0 {
		t.Fatalf("green BaseCI: items = %+v, want none", got)
	}
}
