package runner_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/planner"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
)

const validPlan = `{
  "goal": "Add a reverse command",
  "assumptions": [],
  "tasks": [{
    "id": "add-reverse",
    "title": "Add reverse",
    "kind": "implement",
    "spec": "Reverse the input.",
    "acceptance": ["reverses"],
    "checks": ["go test ./internal/cli -run TestReverse"],
    "owns": ["internal/cli/reverse.go"],
    "depends_on": [],
    "size": "S",
    "complexity": "low",
    "complexity_reason": "small"
  }]
}`

func TestValidateJSONAcceptsMillOutputSchemas(t *testing.T) {
	tests := []struct {
		name   string
		schema json.RawMessage
		doc    string
	}{
		{"plan", planner.PlanSchema, validPlan},
		{"implementer", prompt.ImplementerSchema, `{"summary": "did it", "files_changed": ["a.go"], "notes": "", "needs_decision": false}`},
		{"verifier pass", prompt.VerifierSchema, `{"verdict": "pass", "summary": "ok", "findings": []}`},
		{"verifier findings", prompt.VerifierSchema, `{"verdict": "fail", "summary": "bad", "findings": [{"file": "a.go", "line": 3, "issue": "bug", "blocking": true}]}`},
		{"resolver", prompt.ResolverSchema, `{"summary": "merged", "resolved": ["a.go"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := runner.ValidateJSON(tt.schema, []byte(tt.doc)); err != nil {
				t.Fatalf("ValidateJSON: %v", err)
			}
		})
	}
}

func TestValidateJSONRejectsInvalidDocuments(t *testing.T) {
	planWith := func(old, repl string) string {
		if !strings.Contains(validPlan, old) {
			t.Fatalf("validPlan has no %q", old)
		}
		return strings.Replace(validPlan, old, repl, 1)
	}
	tests := []struct {
		name   string
		schema json.RawMessage
		doc    string
		want   string
	}{
		{"missing required", prompt.ImplementerSchema, `{"summary": "x", "files_changed": []}`, "notes: required property is missing"},
		{"missing nested required", planner.PlanSchema, planWith(`"size": "S",`, ``), "tasks[0].size: required property is missing"},
		{"wrong type", prompt.ImplementerSchema, `{"summary": 3, "files_changed": [], "notes": ""}`, "summary: must be string, got number"},
		{"wrong item type", prompt.ResolverSchema, `{"summary": "x", "resolved": ["a", true]}`, "resolved[1]: must be string, got boolean"},
		{"root wrong type", prompt.ResolverSchema, `[]`, "(root): must be object, got array"},
		{"integer", prompt.VerifierSchema, `{"verdict": "fail", "summary": "x", "findings": [{"file": "a", "line": 1.5, "issue": "i", "blocking": true}]}`, "findings[0].line: must be integer, got number"},
		{"finding without blocking", prompt.VerifierSchema, `{"verdict": "fail", "summary": "x", "findings": [{"file": "a", "line": 1, "issue": "i"}]}`, "findings[0].blocking: required property is missing"},
		{"non-boolean blocking", prompt.VerifierSchema, `{"verdict": "fail", "summary": "x", "findings": [{"file": "a", "line": 1, "issue": "i", "blocking": "yes"}]}`, "findings[0].blocking: must be boolean, got string"},
		{"bad enum", planner.PlanSchema, planWith(`"size": "S"`, `"size": "L"`), "tasks[0].size: must be one of S, M"},
		{"extra property", prompt.ImplementerSchema, `{"summary": "x", "files_changed": [], "notes": "", "extra": 1}`, "extra: property is not allowed"},
		{"nested extra property", prompt.VerifierSchema, `{"verdict": "pass", "summary": "x", "findings": [{"file": "a", "line": 1, "issue": "i", "blocking": true, "sev": "hi"}]}`, "findings[0].sev: property is not allowed"},
		{"minimum", prompt.VerifierSchema, `{"verdict": "pass", "summary": "x", "findings": [{"file": "a", "line": -1, "issue": "i", "blocking": true}]}`, "findings[0].line: must be at least 0"},
		{"minLength", planner.PlanSchema, planWith(`"goal": "Add a reverse command"`, `"goal": ""`), "goal: must be at least 1 characters long"},
		{"pattern", planner.PlanSchema, planWith(`"id": "add-reverse"`, `"id": "Add_Reverse"`), "tasks[0].id: must match pattern"},
		{"minItems", planner.PlanSchema, `{"goal": "g", "assumptions": [], "tasks": []}`, "tasks: must have at least 1 items"},
		{"maxItems", json.RawMessage(`{"type": "array", "maxItems": 1}`), `[1, 2]`, "(root): must have at most 1 items"},
		{"maxLength", json.RawMessage(`{"type": "string", "maxLength": 2}`), `"abc"`, "(root): must be at most 2 characters long"},
		{"maximum", json.RawMessage(`{"type": "number", "maximum": 5}`), `6`, "(root): must be at most 5"},
		{"type array", json.RawMessage(`{"type": ["string", "null"]}`), `1`, "(root): must be string or null, got number"},
		{"not JSON", prompt.ResolverSchema, `{"summary":`, "document is not valid JSON"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := runner.ValidateJSON(tt.schema, []byte(tt.doc))
			if err == nil {
				t.Fatalf("ValidateJSON passed, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestValidateJSONAcceptsTypeArrays(t *testing.T) {
	schema := json.RawMessage(`{"type": ["string", "null"]}`)
	for _, doc := range []string{`"x"`, `null`} {
		if err := runner.ValidateJSON(schema, []byte(doc)); err != nil {
			t.Errorf("ValidateJSON(%s): %v", doc, err)
		}
	}
}

func TestValidateJSONFailsOnUnsupportedSchema(t *testing.T) {
	tests := []struct {
		name   string
		schema string
		want   string
	}{
		{"top-level keyword", `{"type": "object", "oneOf": []}`, `unsupported keyword "oneOf"`},
		{"nested keyword", `{"type": "object", "properties": {"a": {"type": "string", "format": "email"}}}`, `schema at a: unsupported keyword "format"`},
		{"keyword in items", `{"type": "array", "items": {"const": 1}}`, `unsupported keyword "const"`},
		{"additionalProperties schema", `{"type": "object", "additionalProperties": {"type": "string"}}`, `"additionalProperties" is supported only as a boolean`},
		{"unknown type", `{"type": "date"}`, `unknown type "date"`},
		{"bad pattern", `{"type": "string", "pattern": "("}`, `not a valid regular expression`},
		{"schema not JSON", `{`, `schema is not valid JSON`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// The document matches everything the schema could check, so only the
			// unsupported part can fail it.
			err := runner.ValidateJSON(json.RawMessage(tt.schema), []byte(`{}`))
			if err == nil {
				t.Fatalf("ValidateJSON passed, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error = %q, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestExtractJSON(t *testing.T) {
	tests := []struct {
		name string
		text string
		want string
	}{
		{"plain JSON", "  {\"a\": 1}\n", `{"a": 1}`},
		{"json fence with prose", "Here is the result:\n\n```json\n{\"a\": 1}\n```\n\nDone.", `{"a": 1}`},
		{"last fence wins", "```json\n{\"a\": 1}\n```\nthen\n```json\n{\"a\": 2}\n```", `{"a": 2}`},
		{"bare fence", "Result:\n```\n{\"a\": 1}\n```", `{"a": 1}`},
		{"other language fence ignored", "```go\nfunc f() {}\n```\n```json\n{\"a\": 1}\n```", `{"a": 1}`},
		{"outermost object in prose", "The answer is {\"a\": {\"b\": 2}} as requested.", `{"a": {"b": 2}}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := runner.ExtractJSON(tt.text)
			if err != nil {
				t.Fatalf("ExtractJSON: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("ExtractJSON = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestExtractJSONFailsWithoutJSON(t *testing.T) {
	for _, text := range []string{"", "I could not finish the task.", "```json\nnot json\n```", "a { broken } b"} {
		if got, err := runner.ExtractJSON(text); err == nil {
			t.Errorf("ExtractJSON(%q) = %q, want an error", text, got)
		}
	}
}
