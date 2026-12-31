package planner

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPlannerPromptAsksForExactOwnsAndSeparateFiles(t *testing.T) {
	t.Parallel()
	want := []string{
		"Tasks that would own the same files can only run one after another; make them one task, or give each task its own files (one file per part, with a small first task that defines the shared types so the rest run in parallel on it).",
		"owns lists the exact files a task changes (e.g. \"internal/foo/bar.go\", \"internal/foo/bar_test.go\", \"README.md\"); never package-wide globs such as internal/tui/*_test.go or internal/foo/**, unless the task creates that package alone. A broad glob makes every other task in that package wait.",
	}
	const oldOwns = `(e.g. "internal/foo/**", "README.md")`
	prompts := map[string]string{
		"Prompt()":       Prompt("goal", "survey", nil),
		"revisePrompt()": revisePrompt("goal", "survey", json.RawMessage(`{}`), []string{"a warning"}, ""),
	}
	for name, raw := range prompts {
		p := strings.Join(strings.Fields(raw), " ")
		for _, rule := range want {
			if !strings.Contains(p, rule) {
				t.Errorf("%s missing rule %q", name, rule)
			}
		}
		if strings.Contains(p, oldOwns) {
			t.Errorf("%s still suggests the old owns glob example %q", name, oldOwns)
		}
	}
}
