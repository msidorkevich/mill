package pipeline

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// codexWireRoles sets roles to run on codex with the given model slugs.
func codexWireRoles(models map[string]string) func(*config.Config) {
	return func(c *config.Config) {
		c.Runner.Roles = map[string]string{}
		c.Runner.Codex.Models = models
		for role := range models {
			c.Runner.Roles[role] = "codex"
		}
	}
}

func TestModelCodexImplementerKeepsItsModelAndClaudeVerifierRunsOnTheFloor(t *testing.T) {
	t.Parallel()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "helo\n"}), impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("fail", "typo: helo"), verdict("pass")},
	}, codexWireRoles(map[string]string{"implementer": "gpt-5.5-codex"}))
	e.modelTask(t, "cx", "S", "low", "")
	if out := e.run(t, "cx"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	wantList(t, "runner models", callModels(e.fake),
		"implementer gpt-5.5-codex", "verifier sonnet", "implementer gpt-5.5-codex", "verifier sonnet")
	wantList(t, "attempt models", e.attemptModels(t, "cx"),
		"implementer 1 gpt-5.5-codex (codex model for implementer)",
		"verifier 1 sonnet (verifier floor sonnet (implementer on codex))",
		"implementer 2 gpt-5.5-codex (codex model for implementer)",
		"verifier 2 sonnet (verifier floor sonnet (implementer on codex))")
}

func TestModelCodexImplementerAndVerifierIgnoreTaskOverride(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, codexWireRoles(map[string]string{"implementer": "gpt-5.5-codex", "verifier": "gpt-5.5"}))
	e.modelTask(t, "pinned", "M", "high", "claude-opus-5-5")
	if out := e.run(t, "pinned"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	wantList(t, "attempt models", e.attemptModels(t, "pinned"),
		"implementer 1 gpt-5.5-codex (codex model for implementer)",
		"verifier 1 gpt-5.5 (codex model for verifier)")
}

func TestModelCodexVerifierOfClaudeImplementer(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, codexWireRoles(map[string]string{"verifier": "gpt-5.5"}))
	e.modelTask(t, "mixed", "S", "low", "")
	if out := e.run(t, "mixed"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	wantList(t, "attempt models", e.attemptModels(t, "mixed"),
		"implementer 1 haiku (mapping S/low)",
		"verifier 1 gpt-5.5 (codex model for verifier)")
}

func TestModelCodexResolverRunsItsCodexModel(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleResolver: {resolved()},
	}, codexWireRoles(map[string]string{"resolver": "gpt-5.5-codex"}))
	e.modelTask(t, "keep", "S", "low", "")
	if _, err := e.p.Resolve(context.Background(), "keep", resolverInput(), t.TempDir()); err != nil {
		t.Fatalf("Resolve: %v\n%s", err, e.out)
	}
	wantList(t, "runner models", callModels(e.fake), "resolver gpt-5.5-codex")
	wantList(t, "attempt models", e.attemptModels(t, "keep"),
		"resolver 1 gpt-5.5-codex (codex model for resolver)")
}
