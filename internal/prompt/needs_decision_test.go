package prompt

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestNeedsDecisionIsRequiredBySchema(t *testing.T) {
	var s struct {
		Properties map[string]struct {
			Type string `json:"type"`
		} `json:"properties"`
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(ImplementerSchema, &s); err != nil {
		t.Fatal(err)
	}
	if got := s.Properties["needs_decision"].Type; got != "boolean" {
		t.Errorf("needs_decision type = %q, want boolean", got)
	}
	if !slices.Contains(s.Required, "needs_decision") {
		t.Errorf("required = %v, want needs_decision in it", s.Required)
	}
}

func TestNeedsDecisionParsesAndDefaultsToFalse(t *testing.T) {
	for raw, want := range map[string]bool{
		`{"summary":"s","files_changed":[],"notes":""}`:                        false,
		`{"summary":"s","files_changed":[],"notes":"","needs_decision":false}`: false,
		`{"summary":"s","files_changed":[],"notes":"","needs_decision":true}`:  true,
	} {
		o, err := ParseImplementer(json.RawMessage(raw))
		if err != nil || o.NeedsDecision != want {
			t.Errorf("ParseImplementer(%s) = %+v, %v; want NeedsDecision %v", raw, o, err, want)
		}
	}
}

func TestNeedsDecisionIsExplainedInImplementerPrompt(t *testing.T) {
	got := Implementer(ImplementerInput{})
	want := "Set needs_decision to true only when the task cannot go on without a decision of the operator"
	if !strings.Contains(got, want) {
		t.Errorf("prompt lacks %q:\n%s", want, got)
	}
}
