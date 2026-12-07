package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// gateReqVerdict is a failing verifier step with one finding about file, marked gate_required
// when gateRequired is set.
func gateReqVerdict(file, issue string, gateRequired bool) runner.Step {
	fs := []prompt.Finding{{File: file, Line: 1, Issue: issue, GateRequired: gateRequired}}
	b, _ := json.Marshal(map[string]any{"verdict": "fail", "summary": "review of the change", "findings": fs})
	return runner.Step{Output: b}
}

// gateReqEvent is the data of one owns-gate-required event.
type gateReqEvent struct {
	Attempt  int              `json:"attempt"`
	Files    []string         `json:"files"`
	Findings []prompt.Finding `json:"findings"`
}

// gateReqEvents returns the owns-gate-required events of task id.
func gateReqEvents(t *testing.T, e *env, id string) []gateReqEvent {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []gateReqEvent
	for _, ev := range evs {
		if ev.Kind != "owns-gate-required" {
			continue
		}
		var d gateReqEvent
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// gateReqSetup builds goal g1 with task a owning a.txt and sibling b owning b.txt. The fake
// implementer of a writes a.txt and go.sum (owned by no task), then the given steps follow.
func gateReqSetup(t *testing.T, impls []runner.Step, verdicts ...runner.Step) *env {
	t.Helper()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: impls,
		runner.RoleVerifier:    verdicts,
	}, func(c *config.Config) { c.OwnsPolicy = "warn" })
	e.ownsDepsGoal(t,
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b.txt"}},
	)
	return e
}

func TestGateRequiredFindingOnUnownedOutsideFileVerifiesWithNote(t *testing.T) {
	t.Parallel()
	e := gateReqSetup(t,
		[]runner.Step{impl(map[string]string{"a.txt": "a\n", "go.sum": "sum\n"})},
		gateReqVerdict("go.sum", "go.sum is outside the task's owns", true))
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 1 {
		t.Fatalf("implementer ran %d times, want 1", n)
	}
	task, err := e.p.Store.GetTask(context.Background(), "g1/a")
	if err != nil || task.Status != store.TaskVerified {
		t.Fatalf("task = %+v, %v", task, err)
	}
	evs := gateReqEvents(t, e, "g1/a")
	if len(evs) != 1 || evs[0].Attempt != 1 || strings.Join(evs[0].Files, ",") != "go.sum" ||
		len(evs[0].Findings) != 1 || evs[0].Findings[0].File != "go.sum" || !evs[0].Findings[0].GateRequired {
		t.Fatalf("owns-gate-required events = %+v", evs)
	}
	if !strings.Contains(e.out.String(), "g1/a a1 verdict   note: go.sum changed outside owns; the gate needs it") {
		t.Fatalf("log lacks the note:\n%s", e.out)
	}
	if strings.Contains(e.out.String(), "verdict   fail") {
		t.Fatalf("log reports a fail:\n%s", e.out)
	}
}

func TestGateRequiredUnmarkedFindingOnOutsideFileSendsBack(t *testing.T) {
	t.Parallel()
	e := gateReqSetup(t,
		[]runner.Step{impl(map[string]string{"a.txt": "a\n", "go.sum": "sum\n"}), impl(map[string]string{"a.txt": "a2\n"})},
		gateReqVerdict("go.sum", "go.sum should not change", false), verdict("pass"))
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(e.out.String(), "g1/a a1 verdict   fail: 1 finding(s)") {
		t.Fatalf("log:\n%s", e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 2 || !strings.Contains(ps[1], "go.sum should not change") {
		t.Fatalf("implementer prompts = %q", ps)
	}
	if evs := gateReqEvents(t, e, "g1/a"); len(evs) != 0 {
		t.Fatalf("owns-gate-required events = %+v", evs)
	}
}

func TestGateRequiredFindingOnSiblingOwnedFileStaysAFail(t *testing.T) {
	t.Parallel()
	// a's first attempt passes; an operator request then names b.txt, which sibling b owns,
	// so a's second attempt may change it and the verifier's finding about it stays with a.
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"}), impl(map[string]string{"b.txt": "requested\n"})},
		runner.RoleVerifier:    {verdict("pass"), gateReqVerdict("b.txt", "the gate needs b.txt", true)},
	}, func(c *config.Config) { c.OwnsPolicy = "warn"; c.MaxAttempts = 1 })
	e.ownsDepsGoal(t,
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b.txt"}},
	)
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("first run of g1/a = %+v\n%s", out, e.out)
	}
	ctx := context.Background()
	req := prompt.Finding{Source: "operator", File: "b.txt", Issue: "also update b.txt"}
	if err := e.p.Store.RequestChanges(ctx, "g1/a", 1, []prompt.Finding{req}, "changes requested"); err != nil {
		t.Fatal(err)
	}
	if out := e.run(t, "g1/a"); out.Status == store.TaskVerified {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
	f, err := LastFindings(ctx, e.p.Store, "g1/a")
	if err != nil || len(f) != 1 || f[0].File != "b.txt" || !f[0].GateRequired {
		t.Fatalf("findings = %+v, %v", f, err)
	}
	if evs := gateReqEvents(t, e, "g1/a"); len(evs) != 0 {
		t.Fatalf("owns-gate-required events = %+v", evs)
	}

	// The split itself keeps a gate-required finding about a file an unlanded sibling owns.
	a, err := e.p.Store.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	findings := []prompt.Finding{{Source: "verifier", File: "b.txt", Issue: "needed", GateRequired: true}}
	in, notes, files, err := e.p.splitGateRequired(ctx, a, findings, []string{"b.txt"})
	if err != nil || len(in) != 1 || len(notes) != 0 || len(files) != 0 {
		t.Fatalf("in = %+v, notes = %+v, files = %v, err = %v", in, notes, files, err)
	}
}
