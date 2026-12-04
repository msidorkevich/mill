package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

func TestPlannerPromptShowsNarrowCheck(t *testing.T) {
	t.Parallel()
	p := PromptFor("g", "s", nil, Toolchain{NarrowCheck: "./gradlew :app:test --tests 'demo.CalcTest'"})
	for _, want := range []string{
		"Task checks must be narrow (one test or one small package)",
		"check command (check_cmd) on everything, so never repeat it as a task check",
		"Example of a narrow check: `./gradlew :app:test --tests 'demo.CalcTest'`",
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
	if !strings.Contains(p, "Task checks must be narrow (one test or one small package)") {
		t.Errorf("prompt lacks the narrow checks rule")
	}
	if p != Prompt("g", "s", nil) {
		t.Errorf("PromptFor without a toolchain differs from Prompt")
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
