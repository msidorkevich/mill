package pipeline

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// originAttempts returns the role and origin of each attempt of task id, in order.
func originAttempts(t *testing.T, e *env, id string) [][2]string {
	t.Helper()
	atts, err := e.p.Store.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var got [][2]string
	for _, a := range atts {
		got = append(got, [2]string{a.Role, a.Origin})
	}
	return got
}

// originWantAll checks that task id has want attempts, all with origin.
func originWantAll(t *testing.T, e *env, id string, want int, origin string) {
	t.Helper()
	got := originAttempts(t, e, id)
	if len(got) != want {
		t.Fatalf("attempts = %v, want %d", got, want)
	}
	for _, a := range got {
		if a[1] != origin {
			t.Fatalf("attempts = %v, want every origin %q", got, origin)
		}
	}
}

func originHelloScript() runner.Script {
	return runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}
}

func TestPipelineRunRecordsRunOrigin(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, originHelloScript(), nil)
	e.task(t, "hello")
	if out := e.run(t, "hello"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	originWantAll(t, e, "hello", 2, store.OriginRun)
}

func TestRunUnderAttemptOriginRecordsItOnImplementerAndVerifier(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, originHelloScript(), nil)
	e.task(t, "hello")
	out, err := e.p.Run(WithAttemptOrigin(context.Background(), store.OriginKeepCIFix), "hello")
	if err != nil || out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, %v\n%s", out, err, e.out)
	}
	got := originAttempts(t, e, "hello")
	if len(got) != 2 || got[0] != [2]string{"implementer", store.OriginKeepCIFix} || got[1] != [2]string{"verifier", store.OriginKeepCIFix} {
		t.Fatalf("attempts = %v", got)
	}
}

func TestResolveWithoutOriginRecordsResolveOrigin(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{runner.RoleResolver: {resolved()}}, nil)
	e.task(t, "keep")
	if _, err := e.p.Resolve(context.Background(), "keep", resolverInput(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	originWantAll(t, e, "keep", 1, store.OriginResolve)
}

func TestResolveKeepsOriginSetByCaller(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{runner.RoleResolver: {resolved()}}, nil)
	e.task(t, "keep")
	ctx := WithAttemptOrigin(context.Background(), store.OriginKeepResolve)
	if _, err := e.p.Resolve(ctx, "keep", resolverInput(), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	originWantAll(t, e, "keep", 1, store.OriginKeepResolve)
}
