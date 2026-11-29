package pipeline

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// verReqIssue is the verifier's first-attempt finding about lib.txt, a file no task owns.
const verReqIssue = "empty input crashes the parser and no test covers it"

// verReqFinding is verReqIssue as the pipeline records it.
var verReqFinding = prompt.Finding{Source: "verifier", File: "lib.txt", Line: 1, Issue: verReqIssue}

// verReqSetup builds goal g1 with task a owning a.txt and sibling b owning b.txt, under the
// given owns policy. The fake implementer writes a.txt, then the files of second; the
// verifier fails the first attempt with verReqIssue and passes the second.
func verReqSetup(t *testing.T, policy string, second map[string]string) *env {
	t.Helper()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"}), impl(second)},
		runner.RoleVerifier:    {fileVerdict("fail", [2]string{"lib.txt", verReqIssue}), verdict("pass")},
	}, func(c *config.Config) { c.OwnsPolicy = policy; c.MaxAttempts = 3 })
	e.ownsDepsGoal(t,
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b.txt"}},
	)
	return e
}

// verReqRefusals returns the data of the attempt-findings events of task id that carry mill
// findings (owns refusals among them).
func verReqRefusals(t *testing.T, e *env, id string) []string {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		if ev.Kind == "attempt-findings" && strings.Contains(string(ev.Data), `"source":"mill"`) {
			out = append(out, string(ev.Data))
		}
	}
	return out
}

// verReqScope returns ScopeRequests of id and fails the test on error.
func verReqScope(t *testing.T, e *env, id string) []prompt.Finding {
	t.Helper()
	got, err := ScopeRequests(context.Background(), e.p.Store, id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFailedVerdictFindingsAreRequestsOfTheNextAttempt(t *testing.T) {
	t.Parallel()
	e := verReqSetup(t, "warn", map[string]string{"lib_test.txt": "regression test for empty input\n"})
	out := e.run(t, "g1/a")
	if out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	if r := verReqRefusals(t, e, "g1/a"); len(r) != 0 {
		t.Fatalf("the attempt was refused: %+v", r)
	}
	ip, vp := prompts(e.fake, runner.RoleImplementer), prompts(e.fake, runner.RoleVerifier)
	if len(ip) != 2 || len(vp) != 2 {
		t.Fatalf("implementer prompts = %d, verifier prompts = %d, want 2 each", len(ip), len(vp))
	}
	for role, ps := range map[string][]string{"implementer": ip, "verifier": vp} {
		if strings.Contains(ps[0], requestsHeading) {
			t.Fatalf("first %s prompt has a requests section:\n%s", role, ps[0])
		}
		at := strings.Index(ps[1], requestsHeading)
		if at < 0 || !strings.Contains(ps[1][at:], "[verifier] lib.txt:1: "+verReqIssue) {
			t.Fatalf("second %s prompt does not list the verifier finding as a request:\n%s", role, ps[1])
		}
	}
	if !strings.Contains(vp[1], "Changes and tests that address these requests are in scope, including tests in files outside the files the task owns") {
		t.Fatalf("second verifier prompt lacks the in-scope sentence:\n%s", vp[1])
	}
	if got := verReqScope(t, e, "g1/a"); len(got) != 0 {
		t.Fatalf("ScopeRequests after a passing verdict = %+v, want none", got)
	}
}

func TestOwnsCheckAllowsFileNamedInFailedVerdict(t *testing.T) {
	t.Parallel()
	e := verReqSetup(t, "enforce", map[string]string{"lib.txt": "handles empty input\n"})
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	if r := verReqRefusals(t, e, "g1/a"); len(r) != 0 {
		t.Fatalf("the attempt was refused: %+v", r)
	}
	evs := ownsReqEvents(t, e, "g1/a")
	if len(evs) != 1 || strings.Join(evs[0].Files, ",") != "lib.txt" || strings.Join(evs[0].Requested, ",") != "lib.txt" {
		t.Fatalf("owns-outside events = %+v", evs)
	}
}

func TestScopeRequestsKeepsOnlyLatestFailedVerdictFindings(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	ctx := context.Background()
	e.task(t, "judged")
	verdictEvent := func(n int, v string, fs ...prompt.Finding) {
		t.Helper()
		if fs == nil {
			fs = []prompt.Finding{}
		}
		vo := prompt.VerifierOutput{Verdict: v, Summary: "review", Findings: fs}
		if _, err := e.p.Store.AppendEvent(ctx, "task-verdict", "", "judged", map[string]any{"attempt": n, "head": "abc", "verdict": vo}); err != nil {
			t.Fatal(err)
		}
	}
	op := prompt.Finding{Source: "operator", Issue: "rename the flag"}
	first := prompt.Finding{Source: "verifier", File: "x.go", Issue: "first"}
	second := prompt.Finding{Source: "verifier", File: "y.go", Issue: "second"}
	sibling := prompt.Finding{Source: "verifier", File: "z.go", Issue: "belongs to a sibling"}

	verdictEvent(1, "fail", first)
	if err := e.p.recordFindings(ctx, "judged", 1, []prompt.Finding{first}); err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.RequestChanges(ctx, "judged", 1, []prompt.Finding{op}, "changes requested"); err != nil {
		t.Fatal(err)
	}
	if got, want := verReqScope(t, e, "judged"), []prompt.Finding{op, first}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the first failed verdict = %+v, want %+v", got, want)
	}

	// A later failed verdict replaces the earlier one's findings; those it left to a sibling
	// task are not requests.
	verdictEvent(2, "fail", second, sibling)
	if _, err := e.p.Store.AppendEvent(ctx, "verifier-out-of-scope", "", "judged", map[string]any{"attempt": 2, "findings": []prompt.Finding{sibling}, "owners": map[string][]string{"z.go": {"g1/b"}}}); err != nil {
		t.Fatal(err)
	}
	if got, want := verReqScope(t, e, "judged"), []prompt.Finding{op, second}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the second failed verdict = %+v, want %+v", got, want)
	}

	// A passing verdict clears them; the operator request stays.
	verdictEvent(3, "pass")
	if got, want := verReqScope(t, e, "judged"), []prompt.Finding{op}; !reflect.DeepEqual(got, want) {
		t.Fatalf("after the passing verdict = %+v, want %+v", got, want)
	}
}
