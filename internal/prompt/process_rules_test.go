package prompt

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

const (
	timingRule = "- Reproduce timing problems only with GOMAXPROCS, -race and -count; never start background CPU load (yes, stress tools, busy loops)."
	stopRule   = "- Stop every background process you started before you finish."
)

// processRulePrompts builds the implementer, fixer (implementer with findings) and resolver
// prompts.
func processRulePrompts() map[string]string {
	t := taskspec.Spec{ID: "g/greet", Title: "Greet", Kind: "implement", Spec: "make greet say hello"}
	return map[string]string{
		"implementer": Implementer(ImplementerInput{Task: t, CheckCmd: "make check", Attempt: 1, MaxAttempts: 3}),
		"fixer": Implementer(ImplementerInput{Task: t, CheckCmd: "make check", Attempt: 2, MaxAttempts: 3,
			Findings: []Finding{{Source: "gate", Issue: "`make check` failed"}}}),
		"resolver": Resolver(ResolverInput{Task: t, CheckCmd: "make check",
			Conflicts: []ConflictFile{{Path: "greet.go", Hunks: "<<<<<<< HEAD\n=======\n>>>>>>> x\n"}}}),
	}
}

func TestProcessRulesAreInImplementerFixerAndResolverPrompts(t *testing.T) {
	t.Parallel()
	for role, p := range processRulePrompts() {
		for _, rule := range []string{timingRule, stopRule} {
			if strings.Count(p, rule+"\n") != 1 {
				t.Errorf("%s prompt does not contain rule %q exactly once:\n%s", role, rule, p)
			}
		}
	}
}

func TestProcessRulePromptsDoNotSuggestBackgroundCPULoad(t *testing.T) {
	t.Parallel()
	forbidden := []string{"stress", "busy loop", "load generator", "cpu load", "cpu burn", "burner", "long experiment", "background load"}
	for role, p := range processRulePrompts() {
		// The rule forbidding CPU load necessarily names it; check the rest of the prompt.
		text := strings.ToLower(strings.ReplaceAll(p, timingRule+"\n", ""))
		for _, word := range forbidden {
			if strings.Contains(text, word) {
				t.Errorf("%s prompt suggests background CPU load (%q):\n%s", role, word, p)
			}
		}
	}
}
