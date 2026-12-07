package prompt

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func TestImplementerAllowsGateRequiredChangeOutsideOwns(t *testing.T) {
	p := Implementer(ImplementerInput{Task: taskspec.Spec{ID: "t1", Owns: []string{"a.go"}}, Attempt: 1, MaxAttempts: 3})
	if strings.Contains(p, "Do not change files outside the task's scope to make checks pass") {
		t.Error("prompt still forbids every change outside the task's scope")
	}
	for _, want := range []string{
		"A change outside the files the task owns is allowed only when the task's checks or check_cmd fail without it.",
		"Keep such a change minimal",
		"never make it in a file another task of the goal owns",
		"explain it in your summary, which mill uses as the commit message: name the file and say why the gate needs it.",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
}

func TestVerifierSchemaHasOptionalGateRequired(t *testing.T) {
	var schema struct {
		Properties struct {
			Findings struct {
				Items struct {
					Properties map[string]struct {
						Type string `json:"type"`
					} `json:"properties"`
					Required []string `json:"required"`
				} `json:"items"`
			} `json:"findings"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(VerifierSchema, &schema); err != nil {
		t.Fatal(err)
	}
	items := schema.Properties.Findings.Items
	if got := items.Properties["gate_required"].Type; got != "boolean" {
		t.Errorf("gate_required type = %q, want boolean", got)
	}
	if slices.Contains(items.Required, "gate_required") {
		t.Error("gate_required must be optional")
	}
}

func TestParseVerifierKeepsGateRequired(t *testing.T) {
	o, err := ParseVerifier(json.RawMessage(`{"verdict":"fail","summary":"s","findings":[
		{"file":"a.go","line":1,"issue":"outside owns","gate_required":true},
		{"file":"b.go","line":2,"issue":"bug","gate_required":false},
		{"file":"c.go","line":3,"issue":"bug"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{true, false, false} {
		if got := o.Findings[i].GateRequired; got != want {
			t.Errorf("finding %d GateRequired = %v, want %v", i+1, got, want)
		}
	}
	if got, want := o.Findings[0].String(), "[verifier] a.go:1: outside owns"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

func TestVerifierExplainsGateRequiredChangesOutsideOwns(t *testing.T) {
	in := VerifierInput{Task: taskspec.Spec{ID: "t1"}, BaseSHA: "0123456789abcdef", OutsideOwns: []string{"b.go"}}
	p := Verifier(in)
	for _, want := range []string{"gate_required true", "gate_required false", "commit messages from `git log 0123456789ab..HEAD`"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	in.OutsideOwns = nil
	if p := Verifier(in); strings.Contains(p, "gate_required") {
		t.Errorf("prompt mentions gate_required with no files outside owns:\n%s", p)
	}
}
