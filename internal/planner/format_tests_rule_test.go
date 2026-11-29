package planner

import (
	"strings"
	"testing"
)

func TestPromptFormatTestsRuleGivesTaskTheTestsMatchingChangedOutput(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"When a task changes an output format (a log line, a printed message, an error text, JSON fields)",
		"search the repository's tests for that output (the format string or a distinctive part of it)",
		"Add the matching test files to the task's owns, or make the task depend on the task that owns them",
		"Matching tests outside the goal belong to the task",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}
