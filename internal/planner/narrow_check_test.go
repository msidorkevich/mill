package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

func TestPlannerPromptShowsNarrowCheck(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(PromptFor("g", "s", nil, Toolchain{NarrowCheck: "./gradlew :app:test --tests 'demo.CalcTest'"})), " ")
	for _, want := range []string{
		"Task checks must be narrow.",
		"The gate already runs the project's check command (check_cmd) over everything, so never repeat it as a task check",
		"Each task check must exercise only that task's own tests",
		"Example of a narrow check: `./gradlew :app:test --tests 'demo.CalcTest'`",
		"A task check that matches broad_checks while check_cmd matches covering_checks is flagged as",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestPlannerPromptNamesNoToolWithoutNarrowCheck(t *testing.T) {
	t.Parallel()
	p := PromptFor("g", "s", nil, Toolchain{})
	for _, tool := range []string{"go test", "-run", "gradlew", "For Go", "For Gradle", "Example of a narrow check"} {
		if strings.Contains(p, tool) {
			t.Errorf("prompt without narrow_check mentions %q", tool)
		}
	}
	if !strings.Contains(p, "Task checks must be narrow.") {
		t.Errorf("prompt lacks the narrow checks rule")
	}
	if p != Prompt("g", "s", nil) {
		t.Errorf("PromptFor without a toolchain differs from Prompt")
	}
}

func TestPromptStatesNarrowCheckRuleWithoutToolNames(t *testing.T) {
	t.Parallel()
	const sentence = "Task checks must be narrow. The gate already runs the project's check command (check_cmd) over everything, so never repeat it as a task check"
	const flagged = "A task check that matches broad_checks while check_cmd matches covering_checks is flagged as a broad check and sent back to be narrowed."
	for _, tc := range []Toolchain{{}, {NarrowCheck: "go test -run 'TestName' ./pkg/"}} {
		p := PromptFor("g", "s", nil, tc)
		for _, want := range []string{sentence, "Each task check must exercise only that task's own tests", flagged} {
			if !strings.Contains(strings.Join(strings.Fields(p), " "), want) {
				t.Errorf("prompt with narrow check %q missing %q", tc.NarrowCheck, want)
			}
		}
	}
	p := PromptFor("g", "s", nil, Toolchain{})
	rule := p[strings.Index(p, "- Task checks must be narrow"):]
	rule = rule[:strings.Index(rule, "- Test tasks")]
	for _, tool := range []string{"go test", "gradle", "gradlew"} {
		if strings.Contains(rule, tool) {
			t.Errorf("narrow check rule mentions %q without narrow_check", tool)
		}
	}
}

func TestPlannerPromptPassesNarrowCheckFromOptions(t *testing.T) {
	t.Parallel()
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(validPlan, 0.25)}})
	o := options(t, f)
	o.NarrowCheck = "go test -run 'TestName' ./pkg/"
	if _, err := Generate(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	calls := f.Calls()
	if len(calls) != 1 || !strings.Contains(calls[0].Prompt, "Example of a narrow check: `go test -run 'TestName' ./pkg/`") {
		t.Errorf("planner prompt lacks Options.NarrowCheck")
	}
}
