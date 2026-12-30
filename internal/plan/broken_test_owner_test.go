package plan

import (
	"slices"
	"testing"
)

const mergeOrderTest = "internal/tui/merge_order_test.go"

func brokenPlan() (Plan, string) {
	a := task("a")
	a.Spec = "change merge order; " + mergeOrderTest + " asserts the old order"
	a.Owns = []string{"internal/tui/merge_order.go"}
	b := task("b", "a")
	b.Owns = []string{mergeOrderTest}
	want := `task "a" changes behaviour that ` + mergeOrderTest + ` asserts, but task "b" owns that test: keep the change and the update of the test it breaks in one task`
	return mk(a, b), want
}

func TestBrokenTestOwnerWarnsWhenDependentOwnsNamedTestFile(t *testing.T) {
	t.Parallel()
	p, want := brokenPlan()
	got := p.BrokenTestOwnerWarningValues()
	if len(got) != 1 || got[0].Kind != BrokenTestOwner || got[0].Text != want || !slices.Equal(got[0].Tasks, []string{"a", "b"}) {
		t.Errorf("warnings = %+v, want one with text %q", got, want)
	}
	if w := p.BrokenTestOwnerWarnings(); !slices.Equal(w, []string{want}) {
		t.Errorf("texts = %q", w)
	}
}

func TestBrokenTestOwnerWarnsForAcceptanceNamingTestFile(t *testing.T) {
	t.Parallel()
	p, _ := brokenPlan()
	p.Tasks[0].Spec = "change merge order"
	p.Tasks[0].Acceptance = []string{"`" + mergeOrderTest + "` still passes"}
	if got := p.BrokenTestOwnerWarningValues(); len(got) != 1 {
		t.Errorf("warnings = %+v, want one", got)
	}
}

func TestBrokenTestOwnerNoWarningWhenNamingTaskOwnsTestFile(t *testing.T) {
	t.Parallel()
	p, _ := brokenPlan()
	p.Tasks[0].Owns = append(p.Tasks[0].Owns, mergeOrderTest)
	p.Tasks[1].Owns = []string{"internal/tui/other_test.go"}
	if got := p.BrokenTestOwnerWarningValues(); len(got) != 0 {
		t.Errorf("warnings = %+v, want none", got)
	}
}

func TestBrokenTestOwnerWarnsForTestNameNamedByBothTasks(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Spec = "change the order; TestMergeOrderSorts must keep passing"
	a.Owns = []string{"internal/tui/merge_order.go"}
	b := task("b")
	b.Acceptance = []string{"TestMergeOrderSorts asserts the new order"}
	b.Owns = []string{"internal/tui/merge_order_test.go"}
	got := mk(a, b).BrokenTestOwnerWarningValues()
	want := `task "a" changes behaviour that TestMergeOrderSorts asserts, but task "b" owns that test: keep the change and the update of the test it breaks in one task`
	if len(got) != 1 || got[0].Text != want {
		t.Errorf("warnings = %+v, want %q", got, want)
	}
	a.Owns = append(a.Owns, "internal/tui/x_test.go")
	if got := mk(a, b).BrokenTestOwnerWarningValues(); len(got) != 0 {
		t.Errorf("warnings = %+v, want none when the naming task owns tests of the package", got)
	}
}

func TestBrokenTestOwnerNoWarningForUnrelatedPlan(t *testing.T) {
	t.Parallel()
	a := task("a")
	a.Owns = []string{"internal/x/x.go"}
	b := task("b")
	b.Owns = []string{"internal/y/y_test.go"}
	if got := mk(a, b).BrokenTestOwnerWarningValues(); len(got) != 0 {
		t.Errorf("warnings = %+v, want none", got)
	}
}

func TestBrokenTestOwnerIsPartOfWarningValuesFor(t *testing.T) {
	t.Parallel()
	p, want := brokenPlan()
	if got := p.WarningsFor("", Toolchain{}); !slices.Contains(got, want) {
		t.Errorf("WarningsFor = %q, missing %q", got, want)
	}
	n := 0
	for _, v := range p.WarningValuesFor("", Toolchain{}) {
		if v.Kind == BrokenTestOwner {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d broken-test-owner values, want 1", n)
	}
}

func TestBrokenTestOwnerIgnoresTestNamedOnlyAsEvidence(t *testing.T) {
	t.Parallel()
	const name = "TestPlannerKillsLeftoverProcess"
	cistatus := task("cistatus")
	cistatus.Spec = "the goal quoted " + name + " as an unrelated failure"
	cistatus.Owns = []string{"internal/cistatus/cistatus.go", "internal/cistatus/*_test.go"}
	keeper := task("keeper")
	keeper.Acceptance = []string{name + " is not caused by this change"}
	keeper.Owns = []string{"internal/keeper/keeper.go"}
	planner := task("planner")
	planner.Spec = "fix the leftover kill; " + name + " asserts it"
	planner.Owns = []string{"internal/planner/planner.go", "internal/planner/*_test.go"}
	if got := mk(cistatus, keeper, planner).BrokenTestOwnerWarningValues(); len(got) != 0 {
		t.Errorf("warnings = %+v, want none", got)
	}
}

func TestBrokenTestOwnerWarnsWhenNamingTaskChangesTheTestsPackage(t *testing.T) {
	t.Parallel()
	const name = "TestPlannerKillsLeftoverProcess"
	a := task("a")
	a.Spec = "change the planner; " + name + " must keep passing"
	a.Owns = []string{"internal/planner/planner.go"}
	b := task("b")
	b.Spec = name + " asserts the new behaviour"
	b.Owns = []string{"internal/planner/*_test.go"}
	want := `task "a" changes behaviour that ` + name + ` asserts, but task "b" owns that test: keep the change and the update of the test it breaks in one task`
	got := mk(a, b).BrokenTestOwnerWarningValues()
	if len(got) != 1 || got[0].Text != want {
		t.Errorf("warnings = %+v, want %q", got, want)
	}
}
