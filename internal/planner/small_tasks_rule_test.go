package planner

import (
	"encoding/json"
	"strings"
	"testing"
)

var smallTasksPhrases = []string{
	"1 to 20 tasks",
	"prefer size S",
	"One concern per task",
	"complexity high is size S",
	"more than 6 acceptance",
}

func TestPromptPrefersSmallTasks(t *testing.T) {
	t.Parallel()
	prompt := PromptFor("add a greeting", "SURVEY", nil, Toolchain{})
	if strings.Contains(prompt, "1 to 12 tasks") {
		t.Error("prompt still says 1 to 12 tasks")
	}
	for _, want := range smallTasksPhrases {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing rule %q", want)
		}
	}
	revise := revisePrompt("add a greeting", "SURVEY", json.RawMessage(`{}`), []string{"w"}, "")
	for _, want := range smallTasksPhrases {
		if !strings.Contains(revise, want) {
			t.Errorf("revise prompt missing rule %q", want)
		}
	}
}

func TestPlanSchemaAllowsTwentyTasks(t *testing.T) {
	t.Parallel()
	var s struct {
		Properties struct {
			Tasks struct {
				MaxItems int `json:"maxItems"`
			} `json:"tasks"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(PlanSchema, &s); err != nil {
		t.Fatalf("schema is not valid JSON: %v", err)
	}
	if got := s.Properties.Tasks.MaxItems; got != 20 {
		t.Errorf("tasks maxItems = %d, want 20", got)
	}
}
