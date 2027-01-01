package profile

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// runSection returns the "## Run these before you finish" section of an agent prompt.
func runSection(p string) string {
	const heading = "## Run these before you finish"
	i := strings.Index(p, "\n"+heading)
	if i < 0 {
		return ""
	}
	rest := p[i+1:]
	if j := strings.Index(rest[1:], "\n## "); j >= 0 {
		return rest[:j+1]
	}
	return rest
}

func TestCacheHintGoImplementerPromptKeepsTestCache(t *testing.T) {
	t.Parallel()
	cfg := load(t, "go")
	task := taskspec.Spec{ID: "g/greet", Title: "Greet", Kind: "implement", Spec: "make greet say hello"}
	p := prompt.Implementer(prompt.ImplementerInput{Task: task, CheckCmd: "make check", NarrowCheck: cfg.NarrowCheck,
		VerifyHint: cfg.VerifyHint, Attempt: 1, MaxAttempts: 3})
	run := runSection(p)
	if run == "" {
		t.Fatalf("implementer prompt has no 'Run these before you finish' section:\n%s", p)
	}
	want := "Run `go test` without `-count=1`, so unchanged packages come from the test cache; " +
		"use `-count` only to check whether a test is flaky.\n"
	if !strings.Contains(run, want) {
		t.Errorf("'Run these' section lacks the test cache advice %q:\n%s", want, run)
	}
}

func TestCacheHintGradleHintOmitsCount(t *testing.T) {
	t.Parallel()
	const wantHint = "Run the tests of the changed modules with `./gradlew :<module>:test --tests '<pkg.Class>'`; " +
		"narrow to one method with `--tests '<pkg.Class.method>'` (no \"()\")."
	g := load(t, "gradle")
	if g.VerifyHint != wantHint {
		t.Errorf("gradle verify_hint = %q, want it unchanged %q", g.VerifyHint, wantHint)
	}
	if strings.Contains(g.VerifyHint, "-count") {
		t.Errorf("gradle verify_hint mentions -count: %q", g.VerifyHint)
	}
}
