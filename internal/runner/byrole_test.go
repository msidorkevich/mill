package runner

import (
	"context"
	"encoding/json"
	"testing"
)

func TestByRoleDispatchesOnRequestRole(t *testing.T) {
	t.Parallel()
	def := NewFake(Script{RoleVerifier: {{Output: json.RawMessage(`{"who":"default"}`)}}})
	impl := NewFake(Script{RoleImplementer: {{Output: json.RawMessage(`{"who":"impl"}`)}}})
	b := &ByRole{Default: def, Roles: map[Role]Runner{RoleImplementer: impl}}

	res, err := b.Run(context.Background(), Request{Role: RoleImplementer})
	if err != nil || string(res.Output) != `{"who":"impl"}` {
		t.Fatalf("implementer run = %s, %v; want the implementer runner's output", res.Output, err)
	}
	res, err = b.Run(context.Background(), Request{Role: RoleVerifier})
	if err != nil || string(res.Output) != `{"who":"default"}` {
		t.Fatalf("verifier run = %s, %v; want the default runner's output", res.Output, err)
	}
	if len(def.Calls()) != 1 || len(impl.Calls()) != 1 {
		t.Fatalf("calls: default %d, implementer %d; want 1 each", len(def.Calls()), len(impl.Calls()))
	}
}

func TestByRoleRunnerForAndName(t *testing.T) {
	t.Parallel()
	def := NewFake(Script{})
	oc := NewOpencode("opencode", nil)
	b := &ByRole{Default: def, Roles: map[Role]Runner{RolePlanner: oc}}
	if b.RunnerFor(RolePlanner) != Runner(oc) {
		t.Fatal("RunnerFor(planner) is not the planner's override")
	}
	if b.RunnerFor(RoleVerifier) != Runner(def) {
		t.Fatal("RunnerFor(verifier) is not the default runner")
	}
	if got := b.Name(); got != "fake" {
		t.Fatalf("Name() = %q, want the default runner's name %q", got, "fake")
	}
}
