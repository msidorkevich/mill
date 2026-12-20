package planner

import (
	"strings"
	"testing"
)

func TestTestOwnerPromptHasRule(t *testing.T) {
	t.Parallel()
	prompt := PromptFor("add a greeting", "SURVEY", nil, Toolchain{})
	want := "- When a task's new tests call code in files another task of the plan owns or changes (for example a hook document builder or a store method), make the task depend on that task, even if they share no files."
	if !strings.Contains(prompt, want) {
		t.Errorf("prompt missing rule %q", want)
	}
}
