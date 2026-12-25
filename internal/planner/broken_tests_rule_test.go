package planner

import (
	"strings"
	"testing"
)

func TestPlannerPromptKeepsChangeWithTheTestsItBreaks(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"A task that changes behaviour also updates the existing tests that the change breaks, in the same task.",
		"It owns those test files, even when they are in another package",
		"never leave them to a dependent or parallel task",
		"Put tests that span several tasks' features in their own test task",
		"This is about new tests only",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}
