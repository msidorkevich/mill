package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// authPauseRepo is goalRepo (the fan-in plan approved as g1) with max_attempts = 2 and the
// given fake script.
func authPauseRepo(t *testing.T, script string) string {
	t.Helper()
	root := goalRepo(t, script, "")
	cfgPath := project.PathsAt(root).Config
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cfg), "max_attempts = 1\n") {
		t.Fatalf("goalRepo config changed:\n%s", cfg)
	}
	cfg = []byte(strings.Replace(string(cfg), "max_attempts = 1\n", "max_attempts = 2\n", 1))
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// authPauseScript writes the fake script the next mill command plays.
func authPauseScript(t *testing.T, root, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
}

// authPauseExpired makes g1/a and g1/b fail with an expired login. Both start together
// (max_parallel = 2); the short delay keeps a's result from arriving before b has started.
const authPauseExpired = `{"tasks": {
  "g1/a": {"implementer": [{"auth_error": "Failed to authenticate. API Error: 401", "delay_ms": 100}]},
  "g1/b": {"implementer": [{"auth_error": "Failed to authenticate. API Error: 401", "delay_ms": 100}]},
  "g1/c": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// authPauseRecovered makes g1/a and g1/b fail their first attempt and pass their second.
const authPauseRecovered = `{"tasks": {
  "g1/a": {"implementer": [{"error": "gave up"},
                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"error": "gave up"},
                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/c": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

func TestAuthPauseRunPrintsLoginMessageOnceAndKeepsTasksPending(t *testing.T) {
	t.Parallel()
	root := authPauseRepo(t, authPauseExpired)
	r := groupBRun(t, root, "run", "g1")
	// The exit code of a usage limit without --wait-on-limit.
	if r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	msg := "the fake login expired: run `claude auth login`, then `mill run g1`"
	if n := strings.Count(r.stdout+r.stderr, msg); n != 1 {
		t.Fatalf("login message printed %d time(s), want 1:\nstdout:\n%s\nstderr:\n%s", n, r.stdout, r.stderr)
	}
	if n := strings.Count(r.stdout+r.stderr, "login expired"); n != 1 {
		t.Fatalf("\"login expired\" printed %d time(s), want 1:\n%s%s", n, r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout, "--retry-blocked") {
		t.Errorf("the run suggested --retry-blocked for paused tasks:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "g1/c: started") {
		t.Errorf("g1/c started after the login expired:\n%s", r.stdout)
	}
	got := taskStatuses(t, root, "g1/a", "g1/b", "g1/c")
	for id, st := range got {
		if st != store.TaskPending {
			t.Errorf("%s = %s, want pending (not blocked)", id, st)
		}
	}

	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		as, err := s.Attempts(ctx, id)
		if err != nil || len(as) != 1 || as[0].Status != "auth" {
			t.Errorf("%s attempts = %+v, %v; want one auth attempt", id, as, err)
		}
	}
	s.Close()

	// After logging in, `mill run g1` (no --retry-blocked) continues with the full two
	// attempts: a and b fail their first and are verified on their second.
	authPauseScript(t, root, authPauseRecovered)
	r = groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("second run: %+v", r)
	}
	if !strings.Contains(r.stdout, "goal g1: done") {
		t.Errorf("second run output:\n%s", r.stdout)
	}
}

func TestAuthPausePlannerReportsLoginHint(t *testing.T) {
	t.Parallel()
	root := plannerRepo(t) // configures the fake runner; the script is replaced below
	authPauseScript(t, root, `{"planner": [{"auth_error": "Failed to authenticate"}]}`)
	r := run(t, root, nil, "plan", "add a greeting")
	if r.code != ExitError {
		t.Fatalf("code = %d: %+v", r.code, r)
	}
	if want := "the fake login expired: run `claude auth login`, then run `mill plan` again"; !strings.Contains(r.stderr, want) {
		t.Errorf("stderr missing %q:\n%s", want, r.stderr)
	}
	if l := run(t, root, nil, "goal", "list"); !strings.Contains(l.stdout, "no goals") {
		t.Errorf("a goal was created:\n%s", l.stdout)
	}
}
