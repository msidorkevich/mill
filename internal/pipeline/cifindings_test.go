package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestCIFindingsReturnsOneFindingPerFailingCheck(t *testing.T) {
	t.Parallel()
	checks := []CICheck{
		{Name: "lint", State: "success", URL: "https://ci.example/lint"},
		{Name: "unit", State: "failure", URL: "https://ci.example/unit", Summary: "FAIL TestHello", Log: "unit.go:9: boom\n"},
		{Name: "e2e", State: "failure", URL: "https://ci.example/e2e", Summary: "timeout in login"},
	}
	got := CIFindings("0123456789abcdef", checks)
	if len(got) != 2 {
		t.Fatalf("CIFindings = %d findings, want 2: %+v", len(got), got)
	}
	for i, want := range []string{"unit", "e2e"} {
		if got[i].Source != "ci" || got[i].Commit != "0123456789abcdef" {
			t.Fatalf("finding %d = %+v, want source ci and the tested commit", i, got[i])
		}
		if !strings.Contains(got[i].Issue, "CI check `"+want+"` failed") {
			t.Fatalf("finding %d lacks check %q: %q", i, want, got[i].Issue)
		}
	}
	for _, want := range []string{"https://ci.example/unit", "FAIL TestHello", "unit.go:9: boom"} {
		if !strings.Contains(got[0].Issue, want) {
			t.Fatalf("unit finding lacks %q: %q", want, got[0].Issue)
		}
	}
	if strings.Contains(got[0].Issue, "lint") || strings.Contains(got[1].Issue, "lint") {
		t.Fatalf("findings mention the passing check: %+v", got)
	}
}

func TestCIFindingNamesJobURLAsFullLogWhenLogLinesAreExcerpt(t *testing.T) {
	t.Parallel()
	got := CIFindings("0123456789abcdef", []CICheck{{Name: "unit", State: "failure", URL: "https://ci.example/unit", Log: "unit.go:9: boom\n"}})
	if len(got) != 1 {
		t.Fatalf("CIFindings = %+v, want one finding", got)
	}
	want := "These lines are an excerpt; read the full job log at https://ci.example/unit when they do not show the assertion."
	if !strings.Contains(got[0].Issue, want) {
		t.Fatalf("finding lacks %q:\n%s", want, got[0].Issue)
	}
}

func TestCIFindingSaysExcerptMayBePartialWithoutJobURL(t *testing.T) {
	t.Parallel()
	got := CIFindings("0123456789abcdef", []CICheck{{Name: "unit", State: "failure", Log: "unit.go:9: boom\n"}})
	if len(got) != 1 {
		t.Fatalf("CIFindings = %+v, want one finding", got)
	}
	want := "These lines are an excerpt and may be partial; no job URL was reported."
	if !strings.Contains(got[0].Issue, want) {
		t.Fatalf("finding lacks %q:\n%s", want, got[0].Issue)
	}
}

func TestCIFindingWithoutLogLinesKeepsNoLogText(t *testing.T) {
	t.Parallel()
	got := CIFindings("0123456789abcdef", []CICheck{{Name: "unit", State: "failure", URL: "https://ci.example/unit"}})
	if len(got) != 1 {
		t.Fatalf("CIFindings = %+v, want one finding", got)
	}
	want := "The status hook reported no log lines; read the job log at https://ci.example/unit."
	if !strings.Contains(got[0].Issue, want) {
		t.Fatalf("finding lacks %q:\n%s", want, got[0].Issue)
	}
	if strings.Contains(got[0].Issue, "excerpt") {
		t.Fatalf("finding without log lines mentions an excerpt:\n%s", got[0].Issue)
	}
}

func TestCIFindingsWithoutFailingCheckIsEmpty(t *testing.T) {
	t.Parallel()
	if got := CIFindings("0123456789abcdef", []CICheck{{Name: "lint", State: "success"}}); len(got) != 0 {
		t.Fatalf("CIFindings = %+v, want none", got)
	}
	if got := CIFindings("0123456789abcdef", nil); len(got) != 0 {
		t.Fatalf("CIFindings(nil) = %+v, want none", got)
	}
}

func TestCIFindingsOfSendBackReachNextImplementerPrompt(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello again\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "keep")
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	checks := []CICheck{
		{Name: "lint", State: "success", URL: "https://ci.example/lint"},
		{Name: "unit", State: "failure", URL: "https://ci.example/unit", Summary: "FAIL TestHello"},
		{Name: "e2e", State: "failure", URL: "https://ci.example/e2e", Summary: "timeout in login"},
	}
	rsbSendBack(t, e, "keep", "0123456789abcdef", checks)
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 2 {
		t.Fatalf("implementer prompts = %d, want 2", len(ip))
	}
	for _, want := range []string{"[ci] CI check `unit` failed", "https://ci.example/unit", "FAIL TestHello",
		"[ci] CI check `e2e` failed", "https://ci.example/e2e", "timeout in login"} {
		if !strings.Contains(ip[1], want) {
			t.Fatalf("implementer prompt after the CI failure lacks %q:\n%s", want, ip[1])
		}
	}
	if strings.Contains(ip[1], "lint") {
		t.Fatalf("implementer prompt mentions the passing check:\n%s", ip[1])
	}
}

// rsbSendBack sends the task back with the CI findings of checks, as the keeper does.
func rsbSendBack(t *testing.T, e *env, taskID, commit string, checks []CICheck) {
	t.Helper()
	ctx := context.Background()
	n, err := e.p.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.RequestChanges(ctx, taskID, n, CIFindings(commit, checks), "CI failed"); err != nil {
		t.Fatal(err)
	}
}
