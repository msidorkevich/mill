package planner

import (
	"strings"
	"testing"
)

func TestPlannerPromptAsksForWideGraphs(t *testing.T) {
	t.Parallel()
	p := strings.Join(strings.Fields(Prompt("goal", "survey", nil)), " ")
	for _, want := range []string{
		"depends_on is only for a task that needs another task's code, never for ordering",
		"A test task never depends on another test task",
		"an e2e test never depends on another e2e test",
		"The e2e test task depends only on the tasks whose features it tests",
		"A task's own tests go in the task itself, or in a test task that depends only on the feature it tests.",
		"put the tests of one package or module in one test task, or in tasks that own different packages",
		"Never chain test tasks to separate them",
		"deep-chain warning that prints the chain",
		"longest dependency chain is much longer than needed",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}
