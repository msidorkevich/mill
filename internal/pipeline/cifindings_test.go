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

func TestCIFindingsWithoutFailingCheckIsEmpty(t *testing.T) {
	t.Parallel()
	if got := CIFindings("0123456789abcdef", []CICheck{{Name: "lint", State: "success"}}); len(got) != 0 {
		t.Fatalf("CIFindings = %+v, want none", got)
	}
	if got := CIFindings("0123456789abcdef", nil); len(got) != 0 {
		t.Fatalf("CIFindings(nil) = %+v, want none", got)
	}
}

func TestRecordCIFailureFindingsReachNextImplementerPrompt(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello again\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "keep")
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ctx := context.Background()
	checks := []CICheck{
		{Name: "lint", State: "success", URL: "https://ci.example/lint"},
		{Name: "unit", State: "failure", URL: "https://ci.example/unit", Summary: "FAIL TestHello"},
		{Name: "e2e", State: "failure", URL: "https://ci.example/e2e", Summary: "timeout in login"},
	}
	if err := e.p.RecordCIFailure(ctx, "keep", "0123456789abcdef", checks); err != nil {
		t.Fatal(err)
	}
	evs := e.events(t, "keep", "attempt-findings")
	if len(evs) != 1 || evs[0]["attempt"] != float64(2) {
		t.Fatalf("attempt-findings events = %+v", evs)
	}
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

func TestRecordCIFailureWithoutFailingCheckFails(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{}, nil)
	e.task(t, "keep")
	ctx := context.Background()
	err := e.p.RecordCIFailure(ctx, "keep", "0123456789abcdef", []CICheck{{Name: "lint", State: "success"}})
	if err == nil || !strings.Contains(err.Error(), "no failing check") {
		t.Fatalf("RecordCIFailure = %v, want an error about no failing check", err)
	}
	if evs := e.events(t, "keep", "attempt-findings"); len(evs) != 0 {
		t.Fatalf("attempt-findings events = %+v, want none", evs)
	}
}
