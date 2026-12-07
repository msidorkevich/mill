package planner

import (
	"strings"
	"testing"
)

func TestPromptSameFileTasksMustDependOnEachOther(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"When two tasks need the same file, split the work by file where possible.",
		"Two tasks that both edit the same file must never be independent: one must depend on the other.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	if strings.Contains(p, "split the work by file where possible instead of chaining the tasks") {
		t.Errorf("prompt still advises splitting by file instead of chaining without the dependency constraint")
	}
}
