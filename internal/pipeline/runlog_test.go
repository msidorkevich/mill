package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// runlogRunner wraps the fake runner under another runner's name, so the run log names it as
// that runner would be named.
type runlogRunner struct {
	*runner.Fake
	name string
}

func (r runlogRunner) Name() string { return r.name }

// runlogTask creates a task that runs on model, overriding the size-based model choice.
func runlogTask(t *testing.T, e *env, id, model string) {
	t.Helper()
	spec := taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "create hello.txt",
		Acceptance: []string{"hello.txt says hello"}, Owns: []string{}, Size: "S", Model: model}
	if err := e.p.Store.CreateTask(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
}

// runlogScript is a script whose implementer and verifier both pass.
func runlogScript() runner.Script {
	return runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}, budget.Usage{InputTokens: 100, CostUSD: 0.1})},
		runner.RoleVerifier:    {verdict("pass")},
	}
}

// runlogExpectLine fails the test unless the run log has the line.
func runlogExpectLine(t *testing.T, e *env, want string) {
	t.Helper()
	if !strings.Contains(e.out.String(), want+" ") {
		t.Errorf("run log missing line %q:\n%s", want, e.out)
	}
}

func TestRunlogNamesOpencodeRunnerAndModel(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runlogScript(), nil)
	e.p.Runner = runlogRunner{Fake: e.fake, name: "opencode"}
	runlogTask(t, e, "hello", "opencode/glm-5.3")
	e.run(t, "hello")

	runlogExpectLine(t, e, "hello a1 implementer opencode:opencode/glm-5.3 ok")
	runlogExpectLine(t, e, "hello a1 gate      ok")
}

func TestRunlogNamesClaudeModelOnly(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runlogScript(), nil)
	e.p.Runner = runlogRunner{Fake: e.fake, name: "claude"}
	runlogTask(t, e, "hello", "sonnet")
	e.run(t, "hello")

	runlogExpectLine(t, e, "hello a1 implementer sonnet ok")
	if strings.Contains(e.out.String(), "claude:") {
		t.Errorf("claude attempts must not name the runner:\n%s", e.out)
	}
}

func TestRunlogUnwrappedFakeShowsFakeAndModel(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runlogScript(), nil)
	runlogTask(t, e, "hello", "sonnet")
	e.run(t, "hello")

	runlogExpectLine(t, e, "hello a1 implementer fake:sonnet ok")
}

func TestRunlogByRoleNamesTheRoleRunner(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, runlogScript(), nil)
	e.p.Runner = &runner.ByRole{
		Default: runlogRunner{Fake: e.fake, name: "claude"},
		Roles:   map[runner.Role]runner.Runner{runner.RoleImplementer: runlogRunner{Fake: e.fake, name: "opencode"}},
	}
	runlogTask(t, e, "hello", "opencode/glm-5.3")
	e.run(t, "hello")

	runlogExpectLine(t, e, "hello a1 implementer opencode:opencode/glm-5.3 ok")
}
