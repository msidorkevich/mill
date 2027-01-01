package pipeline

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	nbfBlockingIssue = "empty input crashes the parser"
	nbfFollowUpIssue = "the helper name could be clearer"
)

var (
	nbfBlocking = prompt.Finding{Source: "verifier", File: "a.txt", Line: 1, Issue: nbfBlockingIssue}
	nbfFollowUp = prompt.Finding{Source: "verifier", File: "a.txt", Line: 2, Issue: nbfFollowUpIssue, NonBlocking: true}
)

// nbfVerdict is a verifier step reporting the findings, each marked blocking or not.
func nbfVerdict(v string, findings ...prompt.Finding) runner.Step {
	fs := []map[string]any{}
	for _, f := range findings {
		fs = append(fs, map[string]any{"file": f.File, "line": f.Line, "issue": f.Issue, "blocking": !f.NonBlocking})
	}
	b, _ := json.Marshal(map[string]any{"verdict": v, "summary": "review of the change", "findings": fs})
	return runner.Step{Output: b}
}

// nbfSetup builds task "t" whose implementer writes a.txt once per verifier step.
func nbfSetup(t *testing.T, maxAttempts int, verdicts ...runner.Step) *env {
	t.Helper()
	var impls []runner.Step
	for i := range verdicts {
		impls = append(impls, impl(map[string]string{"a.txt": strings.Repeat("a\n", i+1)}))
	}
	e := setup(t, "true", runner.Script{runner.RoleImplementer: impls, runner.RoleVerifier: verdicts},
		func(c *config.Config) { c.MaxAttempts = maxAttempts })
	e.task(t, "t")
	return e
}

// nbfEvents returns the data of the events of task "t" of one kind.
func nbfEvents(t *testing.T, e *env, kind string) []json.RawMessage {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	var out []json.RawMessage
	for _, ev := range evs {
		if ev.Kind == kind {
			out = append(out, ev.Data)
		}
	}
	return out
}

// nbfRecorded checks that exactly one follow-up event holds want for attempt.
func nbfRecorded(t *testing.T, e *env, attempt int, want ...prompt.Finding) {
	t.Helper()
	evs := nbfEvents(t, e, "verifier-follow-up")
	if len(evs) != 1 {
		t.Fatalf("verifier-follow-up events = %d, want 1\n%s", len(evs), e.out)
	}
	var d struct {
		Attempt  int              `json:"attempt"`
		Findings []prompt.Finding `json:"findings"`
	}
	if err := json.Unmarshal(evs[0], &d); err != nil {
		t.Fatal(err)
	}
	if d.Attempt != attempt || !reflect.DeepEqual(d.Findings, want) {
		t.Fatalf("follow-up event = %+v, want attempt %d with %+v", d, attempt, want)
	}
}

func TestNonBlockingOnlyVerdictVerifiesTheTask(t *testing.T) {
	t.Parallel()
	// A fail verdict whose findings are all non-blocking is a pass.
	for _, v := range []string{"pass", "fail"} {
		t.Run(v, func(t *testing.T) {
			t.Parallel()
			e := nbfSetup(t, 3, nbfVerdict(v, nbfFollowUp))
			if out := e.run(t, "t"); out.Status != store.TaskVerified || out.Attempts != 1 {
				t.Fatalf("run = %+v\n%s", out, e.out)
			}
			nbfRecorded(t, e, 1, nbfFollowUp)
			if n := len(nbfEvents(t, e, "attempt-findings")); n != 0 {
				t.Fatalf("attempt-findings events = %d, want 0", n)
			}
			if want := "t a1 verdict   pass with 1 follow-up(s): review of the change"; !strings.Contains(e.out.String(), want) {
				t.Fatalf("log lacks %q:\n%s", want, e.out)
			}
			got := nbfEvents(t, e, "task-verdict")
			if len(got) != 1 || !strings.Contains(string(got[0]), `"non_blocking":true`) {
				t.Fatalf("task-verdict events = %s, want one keeping the marked finding", got)
			}
		})
	}
}

func TestNonBlockingFindingStaysOutOfTheNextAttempt(t *testing.T) {
	t.Parallel()
	e := nbfSetup(t, 3, nbfVerdict("fail", nbfBlocking, nbfFollowUp), nbfVerdict("pass"))
	if out := e.run(t, "t"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	for _, role := range []runner.Role{runner.RoleImplementer, runner.RoleVerifier} {
		ps := prompts(e.fake, role)
		if len(ps) != 2 {
			t.Fatalf("%s prompts = %d, want 2", role, len(ps))
		}
		if !strings.Contains(ps[1], nbfBlockingIssue) || strings.Contains(ps[1], nbfFollowUpIssue) {
			t.Fatalf("second %s prompt should hold only the blocking finding:\n%s", role, ps[1])
		}
	}
	nbfRecorded(t, e, 1, nbfFollowUp)
	if want := "t a1 verdict   fail: 1 finding(s), 1 follow-up(s)"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, e.out)
	}
}

func TestNonBlockingFindingOfFailedVerdictIsNotARequest(t *testing.T) {
	t.Parallel()
	e := nbfSetup(t, 1, nbfVerdict("fail", nbfBlocking, nbfFollowUp))
	if out := e.run(t, "t"); out.Status == store.TaskVerified {
		t.Fatalf("run = %+v, want a failed task\n%s", out, e.out)
	}
	nbfRecorded(t, e, 1, nbfFollowUp)
	got, err := ScopeRequests(context.Background(), e.p.Store, "t")
	if err != nil {
		t.Fatal(err)
	}
	if want := []prompt.Finding{nbfBlocking}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ScopeRequests = %+v, want %+v", got, want)
	}
}

func TestNonBlockingVerifyRecordsFollowUps(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"})},
		runner.RoleVerifier:    {verdict("pass"), nbfVerdict("fail", nbfFollowUp)},
	}, nil)
	e.task(t, "t")
	if out := e.run(t, "t"); out.Status != store.TaskVerified {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	got, stop, err := e.p.Verify(context.Background(), "t")
	if err != nil || stop != "" || got.Verdict != "pass" {
		t.Fatalf("Verify = %+v, %q, %v", got, stop, err)
	}
	nbfRecorded(t, e, 2, nbfFollowUp)
}

func TestNonBlockingUnmarkedFindingsStillFailTheAttempt(t *testing.T) {
	t.Parallel()
	e := nbfSetup(t, 3, verdict("fail", "first problem", "second problem"), verdict("pass"))
	if out := e.run(t, "t"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 2 || !strings.Contains(ps[1], "first problem") || !strings.Contains(ps[1], "second problem") {
		t.Fatalf("implementer prompts lack the findings: %q", ps)
	}
	if n := len(nbfEvents(t, e, "verifier-follow-up")); n != 0 {
		t.Fatalf("verifier-follow-up events = %d, want 0", n)
	}
	if !strings.Contains(e.out.String(), "t a1 verdict   fail: 2 finding(s)\n") {
		t.Fatalf("log = %s", e.out)
	}
}
