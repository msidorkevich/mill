package pipeline

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// agentEnvEntries are the agent_env entries of the tests: two new variables and one that
// replaces an inherited, allowed one.
var agentEnvEntries = []string{"MILL_AGENT_ENV_A=alpha", "MILL_AGENT_ENV_B=beta gamma", "HOME=/agent-env-home"}

// agentEnvValues returns every value env has for name.
func agentEnvValues(env []string, name string) []string {
	var vs []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, name+"="); ok {
			vs = append(vs, v)
		}
	}
	return vs
}

func TestAgentEnvReachesImplementerVerifierAndFixerButNotTheGate(t *testing.T) {
	t.Parallel()
	// The gate fails when it sees an agent_env variable, so a verified task proves it saw none.
	e := setup(t, `test -z "${MILL_AGENT_ENV_A+x}${MILL_AGENT_ENV_B+x}" && grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "hi\n"}),
			impl(map[string]string{"hello.txt": "hello\n"}),
		},
		runner.RoleVerifier: {verdict("pass")},
	}, func(c *config.Config) {
		c.AgentEnv = agentEnvEntries
		c.GateMaxLoad = new(float64) // no load wait: this test is about the environment
	})
	e.task(t, "hello")
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want verified after a fix attempt\n%s", out, e.out)
	}

	var roles []string
	for _, c := range e.fake.Calls() {
		roles = append(roles, string(c.Role))
		for _, entry := range agentEnvEntries {
			name, value, _ := strings.Cut(entry, "=")
			if got := agentEnvValues(c.Env, name); !slices.Equal(got, []string{value}) {
				t.Errorf("%s request: %s = %q, want exactly [%q]", c.Role, name, got, value)
			}
		}
	}
	// Attempt 1's implementer, attempt 2's implementer fixing the gate's findings, then the verifier.
	if want := []string{"implementer", "implementer", "verifier"}; !slices.Equal(roles, want) {
		t.Fatalf("agent roles = %v, want %v", roles, want)
	}
	if !strings.Contains(e.out.String(), "hello a2 gate      ok") {
		t.Fatalf("the second gate did not pass:\n%s", e.out)
	}
}

func TestAgentEnvEmptyKeepsTheAllowedEnvironment(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.GateMaxLoad = new(float64) })
	e.task(t, "hello")
	if out := e.run(t, "hello"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	for _, c := range e.fake.Calls() {
		if got := agentEnvValues(c.Env, "MILL_AGENT_ENV_A"); len(got) != 0 {
			t.Errorf("%s request has MILL_AGENT_ENV_A = %q without agent_env", c.Role, got)
		}
	}
}
