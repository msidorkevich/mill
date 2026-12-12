package pipeline

import (
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestVerifiedTaskWorktreeIsCleanAfterWritingGateAndEditingVerifier(t *testing.T) {
	t.Parallel()
	// The check writes coverage.out into the worktree; the first verifier run edits pkg/a.go.
	edit := verdict("pass")
	edit.Files = map[string]string{"pkg/a.go": "package pkg\n\n// edited by the verifier\n"}
	e := setup(t, `grep -q hello hello.txt && echo cov > coverage.out`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n", "pkg/a.go": "package pkg\n"})},
		runner.RoleVerifier:    {edit, verdict("pass")},
	}, func(c *config.Config) { c.BuildOutputs = []string{"coverage.out"} })
	clock := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
	e.p.Now = func() time.Time { return clock }
	e.task(t, "dirty")
	out := e.run(t, "dirty")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier verifier", got)
	}
	if st, _ := wtGateStatus(t, e, "dirty"); st != "" {
		t.Fatalf("verified task's worktree not clean:\n%s", st)
	}
}
