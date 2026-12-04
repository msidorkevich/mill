package planner

import (
	"strings"
	"testing"
)

func TestPromptForGradleHasTestsGuidance(t *testing.T) {
	p := PromptFor("g", "s", nil, true)
	if !strings.Contains(p, "--tests '<pkg.Class>'") || !strings.Contains(p, "never ./gradlew check") {
		t.Errorf("gradle prompt lacks the --tests guidance")
	}
	if strings.Contains(Prompt("g", "s", nil), "gradlew") {
		t.Errorf("non-gradle prompt mentions gradlew")
	}
	if PromptFor("g", "s", nil, false) != Prompt("g", "s", nil) {
		t.Errorf("non-gradle PromptFor differs from Prompt")
	}
}
