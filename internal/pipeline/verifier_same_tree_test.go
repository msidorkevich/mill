package pipeline

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// changeThenRevertStep is an implementer run that changes hello.txt and writes it back as it
// was: the tree it leaves is the one it started from.
func changeThenRevertStep() runner.Step {
	s := impl(map[string]string{"hello.txt": "hello\n"})
	s.Shell = "echo changed > hello.txt"
	return s
}

func TestRetryWithSameTreeAsFailedVerdictSkipsVerifier(t *testing.T) {
	t.Parallel()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), changeThenRevertStep()},
		runner.RoleVerifier:    {verdict("fail", "say hello world")},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "same")
	out := e.run(t, "same")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v, want blocked at the attempt cap\n%s", out, e.out)
	}
	if got := len(prompts(e.fake, runner.RoleVerifier)); got != 1 {
		t.Fatalf("verifier calls = %d, want 1\n%s", got, e.out)
	}
	if got := len(prompts(e.fake, runner.RoleImplementer)); got != 2 {
		t.Fatalf("implementer calls = %d, want 2\n%s", got, e.out)
	}
	verdicts := e.events(t, "same", "task-verdict")
	if len(verdicts) != 1 {
		t.Fatalf("verdicts = %v, want 1", verdicts)
	}
	var found bool
	for _, ev := range e.events(t, "same", "attempt-findings") {
		if ev["attempt"] != float64(2) {
			continue
		}
		for _, f := range ev["findings"].([]any) {
			fm := f.(map[string]any)
			if fm["source"] == "mill" && fm["issue"] == "attempt 2 changed nothing since the last failed verdict" {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("attempt 2 has no mill finding about the unchanged tree: %v", e.events(t, "same", "attempt-findings"))
	}
	if !strings.Contains(out.Reason, "not verified after 2 attempt(s)") {
		t.Fatalf("reason = %q, want the attempt cap's message", out.Reason)
	}
}

func TestRetryWithChangedTreeRunsVerifier(t *testing.T) {
	t.Parallel()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello world\n"})},
		runner.RoleVerifier:    {verdict("fail", "say hello world"), verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 2 })
	e.task(t, "changed")
	out := e.run(t, "changed")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	if got := len(prompts(e.fake, runner.RoleVerifier)); got != 2 {
		t.Fatalf("verifier calls = %d, want 2\n%s", got, e.out)
	}
	if e.findingsMention(t, "changed", "changed nothing since the last failed verdict") {
		t.Fatalf("a changed tree was reported unchanged: %v", e.events(t, "changed", "attempt-findings"))
	}
}
