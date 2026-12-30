package prompt

import (
	"strings"
	"testing"
)

func TestImplementerPromptEarlierFindingsNewestFirstDeduplicated(t *testing.T) {
	t.Parallel()
	a := Finding{Source: "verifier", File: "a.go", Line: 12, Issue: "issue a"}
	b := Finding{Source: "gate", Issue: "issue b"}
	c := Finding{Source: "verifier", File: "c.go", Issue: "issue c"}
	prev := Finding{Source: "verifier", File: "prev.go", Line: 1, Issue: "previous"}
	req := Finding{Source: "operator", Issue: "requested"}
	p := Implementer(ImplementerInput{
		Task: task, Attempt: 4, MaxAttempts: 5,
		Findings: []Finding{prev},
		Requests: []Finding{req},
		EarlierFindings: []AttemptFindings{
			{Attempt: 1, Findings: []Finding{a, b, req}},
			{Attempt: 3, Findings: []Finding{c, prev}},
			{Attempt: 2, Findings: []Finding{a}},
		},
	})
	const header = "## Findings from earlier attempts (do not reintroduce these mistakes)\n"
	i := strings.Index(p, header)
	if i < 0 {
		t.Fatalf("prompt has no earlier findings section:\n%s", p)
	}
	section := p[i+len(header):]
	if j := strings.Index(section, "\n\n"); j >= 0 {
		section = section[:j]
	}
	lines := strings.Split(section, "\n")
	want := []string{
		"- (attempt 3) [verifier] c.go: issue c",
		"- (attempt 2) [verifier] a.go:12: issue a",
		"- (attempt 1) [gate] issue b",
	}
	if len(lines) != len(want)+1 {
		t.Fatalf("section lines = %q, want %q plus the caller line", lines, want)
	}
	for k, w := range want {
		if lines[k] != w {
			t.Errorf("line %d = %q, want %q", k, lines[k], w)
		}
	}
	if !strings.Contains(lines[len(want)], "every caller of a function you change") {
		t.Errorf("last line = %q, want the caller check", lines[len(want)])
	}
	if i < strings.Index(p, "## Findings from the previous attempt") {
		t.Error("earlier findings come before the previous-attempt findings")
	}
	if strings.Count(p, "prev.go:1") != 1 || strings.Count(p, "requested") != 1 {
		t.Errorf("a finding in Findings or Requests is repeated:\n%s", p)
	}
}

func TestImplementerPromptWithoutEarlierFindingsUnchanged(t *testing.T) {
	t.Parallel()
	in := ImplementerInput{Task: task, Attempt: 2, MaxAttempts: 3, Findings: []Finding{{Source: "gate", Issue: "boom"}}}
	base := Implementer(in)
	in.EarlierFindings = []AttemptFindings{{Attempt: 1}, {Attempt: 2, Findings: in.Findings}}
	if got := Implementer(in); got != base {
		t.Errorf("prompt changed with no new earlier findings:\n%s", got)
	}
	if strings.Contains(base, "earlier attempts") {
		t.Errorf("prompt mentions earlier attempts without any:\n%s", base)
	}
}
