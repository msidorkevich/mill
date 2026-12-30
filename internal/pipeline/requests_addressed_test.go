package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// addressedEvent appends an event with data to the task.
func addressedEvent(t *testing.T, e *env, taskID, kind string, data any) {
	t.Helper()
	if _, err := e.p.Store.AppendEvent(context.Background(), kind, "", taskID, data); err != nil {
		t.Fatal(err)
	}
}

// addressedPassed records an attempt of the task that started now and a passing verdict for it.
func addressedPassed(t *testing.T, e *env, taskID string, n int) {
	t.Helper()
	if _, err := e.p.Store.StartAttempt(context.Background(), taskID, n, "implementer"); err != nil {
		t.Fatal(err)
	}
	addressedEvent(t, e, taskID, "task-verdict", map[string]any{"attempt": n, "verdict": map[string]any{"verdict": "pass", "findings": []any{}}})
}

// addressedScope returns the issues ScopeRequests gives for the task.
func addressedScope(t *testing.T, e *env, taskID string) []string {
	t.Helper()
	var issues []string
	for _, f := range crsRequests(t, e, taskID) {
		issues = append(issues, f.Issue)
	}
	return issues
}

func addressedHas(issues []string, issue string) bool {
	for _, i := range issues {
		if i == issue {
			return true
		}
	}
	return false
}

func TestAddressedRequestIsNotInPromptAfterPassingVerdictOfLaterAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "hello\n"}),
			impl(map[string]string{"hello.txt": "hello world\n"}),
			impl(map[string]string{"hello.txt": "hello world!\n"}),
		},
		runner.RoleVerifier: {verdict("pass"), verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "asked")
	requestsVerified(t, e, "asked")
	requestsSendBack(t, e, "asked", 1, prompt.Finding{Source: "operator", Issue: "say hello world"})
	if out := e.run(t, "asked"); out.Status != store.TaskVerified {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
	requestsSendBack(t, e, "asked", 2, prompt.Finding{Source: "operator", Issue: "add an exclamation mark"})
	if out := e.run(t, "asked"); out.Status != store.TaskVerified {
		t.Fatalf("third run = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 3 {
		t.Fatalf("implementer prompts = %d, want 3", len(ip))
	}
	if !strings.Contains(ip[1], "[operator] say hello world") {
		t.Fatalf("second implementer prompt lacks the request:\n%s", ip[1])
	}
	if strings.Contains(requestsSection(ip[2]), "say hello world") {
		t.Fatalf("third implementer prompt still has the addressed request:\n%s", ip[2])
	}
	if !strings.Contains(ip[2], "[operator] add an exclamation mark") {
		t.Fatalf("third implementer prompt lacks the later request:\n%s", ip[2])
	}
	evs, err := e.p.Store.TaskEvents(context.Background(), "asked")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == "attempt-findings" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("attempt-findings events = %d, want both kept", n)
	}
}

func TestAddressedRequestRecordedAfterPassingVerdictIsReturned(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	e.task(t, "t")
	addressedEvent(t, e, "t", "attempt-findings", map[string]any{"attempt": 1, "findings": []prompt.Finding{{Source: "operator", Issue: "old"}, {Source: "merge-check", Issue: "old merge"}}})
	addressedPassed(t, e, "t", 2)
	if got := addressedScope(t, e, "t"); len(got) != 0 {
		t.Fatalf("requests after a passing verdict = %v, want none", got)
	}
	addressedEvent(t, e, "t", "attempt-findings", map[string]any{"attempt": 2, "findings": []prompt.Finding{{Source: "operator", Issue: "new"}}})
	if got := addressedScope(t, e, "t"); len(got) != 1 || got[0] != "new" {
		t.Fatalf("requests = %v, want only the later one", got)
	}
}

func TestAddressedRequestRecordedDuringPassingAttemptStays(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	e.task(t, "t")
	if _, err := e.p.Store.StartAttempt(context.Background(), "t", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	addressedEvent(t, e, "t", "attempt-findings", map[string]any{"attempt": 1, "findings": []prompt.Finding{{Source: "operator", Issue: "mid-attempt"}}})
	addressedEvent(t, e, "t", "task-verdict", map[string]any{"attempt": 1, "verdict": map[string]any{"verdict": "pass", "findings": []any{}}})
	if got := addressedScope(t, e, "t"); !addressedHas(got, "mid-attempt") {
		t.Fatalf("requests = %v, want the request made during the attempt", got)
	}
}

func TestAddressedPassingVerdictKeepsRequestWhenAttemptStartIsUnknown(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	e.task(t, "t")
	addressedEvent(t, e, "t", "attempt-findings", map[string]any{"attempt": 1, "findings": []prompt.Finding{{Source: "operator", Issue: "keep"}}})
	addressedEvent(t, e, "t", "task-verdict", map[string]any{"attempt": 7, "verdict": map[string]any{"verdict": "pass", "findings": []any{}}})
	if got := addressedScope(t, e, "t"); !addressedHas(got, "keep") {
		t.Fatalf("requests = %v, want the request kept", got)
	}
}

func TestAddressedPassingVerdictDoesNotRetireCIFindings(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	e.task(t, "t")
	addressedEvent(t, e, "t", "attempt-findings", map[string]any{"attempt": 1, "findings": []prompt.Finding{{Source: "ci", Issue: "ci red"}, {Source: "operator", Issue: "op"}}})
	addressedPassed(t, e, "t", 2)
	got := addressedScope(t, e, "t")
	if !addressedHas(got, "ci red") || addressedHas(got, "op") {
		t.Fatalf("requests = %v, want the ci finding only", got)
	}
	crsEvent(t, e, "t", "task-published")
	if got := addressedScope(t, e, "t"); len(got) != 0 {
		t.Fatalf("requests after publish = %v, want none", got)
	}
}
