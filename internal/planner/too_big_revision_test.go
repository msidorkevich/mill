package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

// tooBigTask returns a task JSON object with the given id, size, complexity and dependency.
func tooBigTask(id, size, complexity, deps string) string {
	reason := "ordinary logic"
	return `{"id": "` + id + `", "title": "T", "kind": "implement", "spec": "do it", "acceptance": ["works"],
   "checks": ["go test -run TestX ./a/"], "owns": ["` + id + `.go"], "depends_on": [` + deps + `], "size": "` + size + `", "complexity": "` + complexity + `", "complexity_reason": "` + reason + `"}`
}

func tooBigPlan(tasks ...string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [` + strings.Join(tasks, ",") + `]}`
}

func TestTooBigTaskPlanIsRevisedOnceAndSplitPlanKept(t *testing.T) {
	t.Parallel()
	big := tooBigPlan(tooBigTask("a", "M", "high", ""))
	split := tooBigPlan(tooBigTask("a1", "S", "medium", ""), tooBigTask("a2", "S", "high", `"a1"`))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(big, 0.5), step(split, 0.25), step(big, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || len(res.Plan.Tasks) != 2 || string(res.Raw) != split {
		t.Errorf("result = %+v", res)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for _, want := range []string{
		`task "a" is too big (size M with complexity high): split it into smaller tasks of one concern each`,
		"split each task flagged\nas too big into smaller tasks of one concern each (S where possible, complexity high only on S tasks,\nat most 6 acceptance items), give the new tasks unique ids, and update depends_on, owns and checks to match.",
	} {
		if !strings.Contains(calls[1].Prompt, want) {
			t.Errorf("revision prompt missing %q", want)
		}
	}
}

func TestTooBigTaskRevisionStillTooBigIsKept(t *testing.T) {
	t.Parallel()
	first := tooBigPlan(tooBigTask("a", "M", "high", ""))
	second := tooBigPlan(tooBigTask("b", "M", "high", ""))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(first, 0.5), step(second, 0.25), step(first, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || len(f.Calls()) != 2 || string(res.Raw) != second {
		t.Errorf("result = %+v, %d calls", res, len(f.Calls()))
	}
	if len(res.Plan.TooBigTaskWarnings()) == 0 {
		t.Error("kept plan has no too-big warnings, want the still-too-big task")
	}
}

func TestSmallPlanMakesNoRevisionCall(t *testing.T) {
	t.Parallel()
	small := tooBigPlan(tooBigTask("a", "S", "high", ""))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(small, 0.5), step(small, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 1 || len(f.Calls()) != 1 || res.Revision != RevisionNone {
		t.Errorf("result = %+v, %d calls", res, len(f.Calls()))
	}
}
