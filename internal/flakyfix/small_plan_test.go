package flakyfix

import (
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
)

// smallPlanFor builds the flaky-fix plan of the named tests.
func smallPlanFor(tests ...string) plan.Plan {
	var names []store.FlakyName
	for _, n := range tests {
		names = append(names, store.FlakyName{Kind: store.FlakyTest, Name: n})
	}
	seen := Seen{TaskID: "t1", Where: "attempt 1", Runs: []gate.FlakyRun{flakyGoalRun(tests...)}}
	return fixPlan(flakyGoalConfig(flakyGoalRule), seen, names, map[store.FlakyName]int{})
}

func TestFlakyFixPlanIsOneSmallTask(t *testing.T) {
	for _, tests := range [][]string{{"TestA"}, {"TestA", "TestB", "TestC"}} {
		p := smallPlanFor(tests...)
		if len(p.Tasks) != 1 {
			t.Fatalf("%v: got %d tasks, want 1", tests, len(p.Tasks))
		}
		if got := p.Tasks[0].Size; got != "S" {
			t.Errorf("%v: size = %q, want S", tests, got)
		}
		if n := len(p.Tasks[0].Acceptance); n > 6 {
			t.Errorf("%v: %d acceptance items, want at most 6", tests, n)
		}
		if err := p.Validate(plan.Options{}); err != nil {
			t.Errorf("%v: Validate: %v", tests, err)
		}
		if w := p.TooBigTaskWarnings(); len(w) != 0 {
			t.Errorf("%v: too-big warnings: %v", tests, w)
		}
	}
}
