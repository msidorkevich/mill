package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func rbfEnv(t *testing.T) *env {
	t.Helper()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "rbf")
	return e
}

func rbfSyncFailure(t *testing.T, e *env) {
	t.Helper()
	res := gate.Result{Commands: []gate.CmdResult{{Cmd: "make check", Exit: 2,
		Tail:  "--- FAIL: TestMergeOrderShowsWaitsFor",
		Tests: &gate.TestReport{Failed: []gate.TestCase{{Name: "TestMergeOrderShowsWaitsFor"}}}}}}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	d := store.TaskGateData{Attempt: 1, Head: "0123456789abcdef", Sync: true, Result: raw}
	if _, err := e.p.Store.AppendEvent(context.Background(), "task-gate", "", "rbf", d); err != nil {
		t.Fatal(err)
	}
}

func rbfFindings(t *testing.T, e *env, issue string) {
	t.Helper()
	raw, err := json.Marshal([]prompt.Finding{{Source: "gate", Issue: issue}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.Store.AppendEvent(context.Background(), "attempt-findings", "", "rbf",
		store.AttemptFindingsData{Attempt: 1, Findings: raw}); err != nil {
		t.Fatal(err)
	}
}

func TestRetryAfterSyncBlockGivesImplementerTheGateFailure(t *testing.T) {
	t.Parallel()
	e := rbfEnv(t)
	rbfFindings(t, e, "older attempt finding")
	rbfSyncFailure(t, e)
	if out := e.run(t, "rbf"); out.Status != store.TaskVerified {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 1 {
		t.Fatalf("implementer prompts = %d", len(ip))
	}
	for _, want := range []string{"make check", "TestMergeOrderShowsWaitsFor", "sync gate"} {
		if !strings.Contains(ip[0], want) {
			t.Errorf("prompt lacks %q:\n%s", want, ip[0])
		}
	}
	if strings.Contains(ip[0], "older attempt finding") {
		t.Errorf("prompt carries the superseded findings:\n%s", ip[0])
	}
	if !strings.Contains(e.out.String(), "rbf retry: the sync gate at 01234567 blocked it; giving the attempt its failure") {
		t.Errorf("log lacks the retry line:\n%s", e.out)
	}
}

func TestRetryAfterBlockInsideAttemptKeepsItsFindings(t *testing.T) {
	t.Parallel()
	e := rbfEnv(t)
	rbfFindings(t, e, "the attempt's own finding")
	if out := e.run(t, "rbf"); out.Status != store.TaskVerified {
		t.Fatalf("run = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 1 || !strings.Contains(ip[0], "the attempt's own finding") {
		t.Fatalf("prompt lacks the attempt findings: %v", ip)
	}
	if strings.Contains(e.out.String(), "giving the attempt its failure") {
		t.Errorf("log claims a block failure:\n%s", e.out)
	}
}
