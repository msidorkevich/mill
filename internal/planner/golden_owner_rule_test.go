package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

const gorGolden = "internal/cli/testdata/json-documents.golden"

// gorTask returns a small task JSON object owning the given paths.
func gorTask(id, deps string, owns ...string) string {
	return `{"id": "` + id + `", "title": "T", "kind": "implement", "spec": "do it", "acceptance": ["works"],
   "checks": ["go test -run TestX ./internal/cli/"], "owns": ["` + strings.Join(owns, `", "`) + `"], "depends_on": [` + deps + `], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"}`
}

func gorPlan(tasks ...string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [` + strings.Join(tasks, ",") + `]}`
}

func TestGoldenOwnerPromptHasRule(t *testing.T) {
	t.Parallel()
	prompt := PromptFor("add a greeting", "SURVEY", nil, Toolchain{})
	want := "- A task that adds or changes a --json field, a config key or other pinned output owns the golden or doc file that pins it (for example a testdata/*.golden file or docs/CONFIG.md); never leave it to a later task."
	if !strings.Contains(prompt, want) {
		t.Errorf("prompt missing rule %q", want)
	}
}

func TestGoldenOwnerPlanIsRevisedOnceAndRevisedPlanKept(t *testing.T) {
	t.Parallel()
	bad := gorPlan(gorTask("a", `"b"`, gorGolden), gorTask("b", "", "internal/cli/documents.go"))
	fixed := gorPlan(gorTask("a", `"b"`, "docs/CONFIG.md"), gorTask("b", "", "internal/cli/documents.go", gorGolden))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(bad, 0.5), step(fixed, 0.25), step(bad, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionKept || string(res.Raw) != fixed || len(f.Calls()) != 2 {
		t.Errorf("result = %+v, %d calls; want the revised plan kept after 2 calls", res, len(f.Calls()))
	}
	if w := res.Plan.GoldenOwnerWarnings(); len(w) != 0 {
		t.Errorf("kept plan still has golden-owner warnings: %q", w)
	}
	if !strings.Contains(f.Calls()[1].Prompt, `task "a" owns `+gorGolden) {
		t.Errorf("revision prompt does not carry the golden-owner warning")
	}
}

func TestGoldenOwnerPlanWithoutWarningIsNotRevised(t *testing.T) {
	t.Parallel()
	good := gorPlan(gorTask("a", `"b"`, "docs/CONFIG.md"), gorTask("b", "", "internal/cli/documents.go", gorGolden))
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(good, 0.5), step(good, 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 1 || len(f.Calls()) != 1 || res.Revision != RevisionNone {
		t.Errorf("result = %+v, %d calls; want one call and no revision", res, len(f.Calls()))
	}
}
