package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// cllNextImplementerPrompt verifies a task, records checks as its CI failure, runs it again and
// returns the implementer prompt of that second run.
func cllNextImplementerPrompt(t *testing.T, checks []CICheck) string {
	t.Helper()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello again\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "keep")
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if err := e.p.RecordCIFailure(context.Background(), "keep", "0123456789abcdef", checks); err != nil {
		t.Fatal(err)
	}
	if out := e.run(t, "keep"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 2 {
		t.Fatalf("implementer prompts = %d, want 2", len(ip))
	}
	return ip[1]
}

func TestCILogLinesReachNextImplementerPrompt(t *testing.T) {
	t.Parallel()
	p := cllNextImplementerPrompt(t, []CICheck{{
		Name: "unit", State: "failure", URL: "https://ci.example/job/7", Summary: "Process completed with exit code 1",
		Log: "=== RUN   TestHello\n    hello_test.go:12: got \"hi\", want \"hello\"\n--- FAIL: TestHello (0.00s)\n",
	}})
	for _, want := range []string{
		"[ci] CI check `unit` failed",
		"Process completed with exit code 1",
		"Failing log lines:\n",
		"    === RUN   TestHello\n",
		"        hello_test.go:12: got \"hi\", want \"hello\"\n",
		"    --- FAIL: TestHello (0.00s)",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("implementer prompt after the CI failure lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "reported no log lines") {
		t.Fatalf("implementer prompt says there are no log lines although the hook sent some:\n%s", p)
	}
}

func TestCILogLinesMissingNamesJobURL(t *testing.T) {
	t.Parallel()
	p := cllNextImplementerPrompt(t, []CICheck{{Name: "unit", State: "failure", URL: "https://ci.example/job/7", Summary: "tests failed"}})
	for _, want := range []string{
		"[ci] CI check `unit` failed",
		"The status hook reported no log lines; read the job log at https://ci.example/job/7.",
	} {
		if !strings.Contains(p, want) {
			t.Fatalf("implementer prompt after the CI failure lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "Failing log lines:") {
		t.Fatalf("implementer prompt has a log section without a log:\n%s", p)
	}
}
