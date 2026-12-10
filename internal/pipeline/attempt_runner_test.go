package pipeline

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// attemptRunners returns the role and recorded runner of each attempt of task id, in order.
func attemptRunners(t *testing.T, e *env, id string) [][2]string {
	t.Helper()
	atts, err := e.p.Store.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var got [][2]string
	for _, a := range atts {
		got = append(got, [2]string{a.Role, a.Runner})
	}
	return got
}

func TestPipelineRecordsPlainRunnerNameOnEveryAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, originHelloScript(), nil)
	e.task(t, "hello")
	if out := e.run(t, "hello"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	got := attemptRunners(t, e, "hello")
	if len(got) != 2 || got[0] != [2]string{"implementer", "fake"} || got[1] != [2]string{"verifier", "fake"} {
		t.Fatalf("attempts = %v, want implementer and verifier both on fake", got)
	}
}

func TestPipelineRecordsEachRolesRunnerNameUnderByRole(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, originHelloScript(), nil)
	e.p.Runner = &runner.ByRole{
		Default: runlogRunner{Fake: e.fake, name: "claude"},
		Roles:   map[runner.Role]runner.Runner{runner.RoleImplementer: runlogRunner{Fake: e.fake, name: "codex"}},
	}
	e.task(t, "hello")
	if out := e.run(t, "hello"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	got := attemptRunners(t, e, "hello")
	if len(got) != 2 || got[0] != [2]string{"implementer", "codex"} || got[1] != [2]string{"verifier", "claude"} {
		t.Fatalf("attempts = %v, want implementer on codex and verifier on claude", got)
	}
}
