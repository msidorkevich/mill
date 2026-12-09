package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// ownsdropVerdict is a failing verdict whose one finding names file and carries gateRequired.
func ownsdropVerdict(file string, gateRequired bool) runner.Step {
	b, err := json.Marshal(map[string]any{"verdict": "fail", "summary": "review of the change", "findings": []map[string]any{
		{"file": file, "line": 1, "issue": "touches the file", "gate_required": gateRequired},
	}})
	if err != nil {
		panic(err)
	}
	return runner.Step{Output: b}
}

// ownsdropSetup builds an env under the warn owns policy and a single attempt.
func ownsdropSetup(t *testing.T, script runner.Script) *env {
	t.Helper()
	return setup(t, `true`, script, func(c *config.Config) { c.OwnsPolicy = "warn"; c.MaxAttempts = 1 })
}

func TestOwnsCheckIgnoresDroppedSiblingOwns(t *testing.T) {
	t.Parallel()
	e := ownsdropSetup(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a", "b.txt": "x"})},
		runner.RoleVerifier:    {verdict("pass")},
	})
	e.ownsGoal(t)
	storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskDropped)
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if strings.Contains(e.out.String(), "owned by") {
		t.Fatalf("log names a dropped task as owner:\n%s", e.out)
	}
	if ow := e.ownsOwners(t, "g1/a"); len(ow) != 1 || len(ow[0]) != 0 {
		t.Fatalf("owners = %+v", ow)
	}
	ps := prompts(e.fake, runner.RoleVerifier)
	if len(ps) != 1 || !strings.Contains(ps[0], "- b.txt") {
		t.Fatalf("verifier prompt:\n%v", ps)
	}
}

func TestOwnsCheckReportsLiveSiblingOwnsAlongsideDropped(t *testing.T) {
	t.Parallel()
	e := ownsdropSetup(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a", "b.txt": "x", "d.txt": "x"})},
	})
	e.p.Cfg.OwnsPolicy = "enforce"
	e.ownsDepsGoal(t,
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b.txt"}},
		goalTask{id: "d", owns: []string{"d.txt"}},
	)
	storetest.SetStatus(t, e.p.Store, "g1/d", store.TaskDropped)
	if out := e.run(t, "g1/a"); out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ow := e.ownsOwners(t, "g1/a")
	if len(ow) != 1 || len(ow[0]) != 1 || strings.Join(ow[0]["b.txt"], ",") != "g1/b" {
		t.Fatalf("owners = %+v", ow)
	}
	if _, ok := ow[0]["d.txt"]; ok {
		t.Fatalf("owners name the dropped task for d.txt: %+v", ow)
	}
}

func TestOwnsVerifierFindingForDroppedSiblingFileStaysWithTask(t *testing.T) {
	t.Parallel()
	e := ownsdropSetup(t, runner.Script{
		// a changes only a.txt; the verifier's finding is about b.txt, which only the dropped g1/b owns.
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a"})},
		runner.RoleVerifier:    {ownsdropVerdict("b.txt", false)},
	})
	e.ownsGoal(t)
	storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskDropped)
	if out := e.run(t, "g1/a"); out.Status == store.TaskVerified {
		t.Fatalf("outcome = %+v; the finding was left to a dropped task\n%s", out, e.out)
	}
	if strings.Contains(e.out.String(), "left to them") {
		t.Fatalf("log leaves a finding to a dropped task:\n%s", e.out)
	}
	f, err := LastFindings(context.Background(), e.p.Store, "g1/a")
	if err != nil || len(f) != 1 || f[0].File != "b.txt" {
		t.Fatalf("findings = %+v, %v", f, err)
	}
}

func TestOwnsVerifierGateRequiredNoteForDroppedSiblingFile(t *testing.T) {
	t.Parallel()
	e := ownsdropSetup(t, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a", "b.txt": "x"})},
		runner.RoleVerifier:    {ownsdropVerdict("b.txt", true)},
	})
	e.ownsGoal(t)
	storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskDropped)
	if out := e.run(t, "g1/a"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v; the gate-required change to a dropped task's file was not noted\n%s", out, e.out)
	}
	if !strings.Contains(e.out.String(), "b.txt changed outside owns; the gate needs it") {
		t.Fatalf("log lacks the gate-required note:\n%s", e.out)
	}
}
