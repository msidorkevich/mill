package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

func TestSharedContractRuleInPrompt(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"Tasks that change a shared contract (how something is opened, published or reported) come before the tasks that rely on that behaviour, and those tasks depend on them.",
		"Tasks that can run in parallel must not own test files of the same Go package or Gradle module",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

// scrPlan returns a two-task plan whose tasks both own a test file of internal/foo; task b
// depends on deps.
func scrPlan(deps string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "do a", "acceptance": ["a works"],
   "checks": ["go test -run TestA ./internal/foo/"], "owns": ["internal/foo/a_test.go"], "depends_on": [], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"},
  {"id": "b", "title": "B", "kind": "implement", "spec": "do b", "acceptance": ["b works"],
   "checks": ["go test -run TestB ./internal/foo/"], "owns": ["internal/foo/b_test.go"], "depends_on": [` + deps + `], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"}]}`
}

func TestSharedContractParallelTestPackagePlanIsRevisedOnce(t *testing.T) {
	t.Parallel()
	parallel, chained := scrPlan(""), scrPlan(`"a"`)
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(parallel, 0.5), step(chained, 0.25), step(parallel, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || string(res.Raw) != chained {
		t.Errorf("result = %+v; want the revised plan kept after 2 calls", res)
	}
	if deps := res.Plan.Tasks[1].DependsOn; len(deps) != 1 || deps[0] != "a" {
		t.Errorf("task b depends_on = %q, want [a]", deps)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	for _, want := range []string{
		"# Warnings about your plan",
		`tasks "a" and "b" can run in parallel and both own test files of package internal/foo; make one depend on the other`,
		"make one of two parallel tasks sharing a test package depend on the other",
		strings.TrimSpace(parallel),
	} {
		if !strings.Contains(calls[1].Prompt, want) {
			t.Errorf("revision prompt missing %q", want)
		}
	}
	if strings.Contains(calls[1].Prompt, "broad test run") {
		t.Error("revision prompt names a broad check the plan does not have")
	}
}
