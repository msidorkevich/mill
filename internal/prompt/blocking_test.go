package prompt

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/taskspec"
)

func TestVerifierSchemaRequiresBlocking(t *testing.T) {
	t.Parallel()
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
	if got := items.Properties["blocking"].Type; got != "boolean" {
		t.Errorf("blocking type = %q, want boolean", got)
	}
	if !slices.Contains(items.Required, "blocking") {
		t.Error("blocking must be required")
	}
}

func TestParseVerifierMakesVerdictAgreeWithBlockingMarks(t *testing.T) {
	t.Parallel()
	const (
		yes      = `,"blocking":true`
		no       = `,"blocking":false`
		unmarked = ``
	)
	tests := []struct {
		name        string
		verdict     string
		marks       []string
		wantVerdict string
		nonBlocking []bool
	}{
		{"fail with only non-blocking findings passes", "fail", []string{no, no}, "pass", []bool{true, true}},
		{"fail with a blocking finding stays", "fail", []string{no, yes}, "fail", []bool{true, false}},
		{"unmarked finding of a fail is blocking", "fail", []string{unmarked, no}, "fail", []bool{false, true}},
		{"pass with a blocking finding fails", "pass", []string{yes}, "fail", []bool{false}},
		{"unmarked finding of a pass is non-blocking", "pass", []string{unmarked}, "pass", []bool{true}},
		{"unmarked finding stays non-blocking when the pass fails", "pass", []string{unmarked, yes}, "fail", []bool{true, false}},
		{"pass with a non-blocking finding stays", "pass", []string{no}, "pass", []bool{true}},
		{"pass without findings stays", "pass", nil, "pass", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var fs []string
			for _, m := range tt.marks {
				fs = append(fs, `{"file":"a.go","line":1,"issue":"i"`+m+`}`)
			}
			o, err := ParseVerifier(json.RawMessage(`{"verdict":"` + tt.verdict + `","summary":"s","findings":[` + strings.Join(fs, ",") + `]}`))
			if err != nil {
				t.Fatal(err)
			}
			if o.Verdict != tt.wantVerdict {
				t.Errorf("verdict = %q, want %q", o.Verdict, tt.wantVerdict)
			}
			var got []bool
			for _, f := range o.Findings {
				got = append(got, f.NonBlocking)
			}
			if !slices.Equal(got, tt.nonBlocking) {
				t.Errorf("NonBlocking = %v, want %v", got, tt.nonBlocking)
			}
		})
	}
}

func TestFindingStringMarksOnlyNonBlockingFindings(t *testing.T) {
	t.Parallel()
	f := Finding{Source: "verifier", File: "a.go", Line: 2, Issue: "rename x"}
	if got, want := f.String(), "[verifier] a.go:2: rename x"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
	f.NonBlocking = true
	if got, want := f.String(), "[verifier] a.go:2: rename x (non-blocking)"; got != want {
		t.Errorf("String() = %q, want %q", got, want)
	}
}

func TestVerifierExplainsBlockingFindings(t *testing.T) {
	t.Parallel()
	in := VerifierInput{Task: taskspec.Spec{ID: "t1"}, Requests: []Finding{{Source: "operator", Issue: "rename it"}}}
	p := Verifier(in)
	for _, want := range []string{
		"true only when an acceptance criterion or a request made after planning is not met, or the change has a bug",
		"Style, naming, refactoring ideas, extra tests and similar suggestions are blocking false",
		`verdict "fail" only with at least one blocking finding`,
		"Non-blocking findings are recorded as follow-ups of the goal and do not cost an attempt",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
	in.Requests = nil
	in.OutsideOwns = []string{"b.go"}
	p = Verifier(in)
	for _, want := range []string{
		"true only when an acceptance criterion is not met, or the change has a bug",
		"A change outside the owned files that nothing requires is a blocking finding",
		"gate_required true and blocking false",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt lacks %q:\n%s", want, p)
		}
	}
}
