package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// wtVerifySetup creates task id in a temp repo whose gate checks hello.txt, with an
// implementer that writes it and the verifier playing steps.
func wtVerifySetup(t *testing.T, id string, tweak func(*config.Config), steps ...runner.Step) *env {
	t.Helper()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    steps,
	}, tweak)
	e.task(t, id)
	return e
}

// wtVerifyEditing is a passing verifier run that also changes the tracked README.
func wtVerifyEditing(v string, findings ...string) runner.Step {
	s := verdict(v, findings...)
	s.Files = map[string]string{"README": "changed by the verifier\n"}
	return s
}

// wtVerifyCommitting is a passing verifier run that commits a change to README.
func wtVerifyCommitting() runner.Step {
	s := verdict("pass")
	s.Shell = `echo committed > README && git -c user.name=v -c user.email=v@example.com commit -q -am "verifier commit"`
	return s
}

// wtVerifyWorktree checks that the task's worktree is clean, README is as committed on main
// and HEAD is head (when set), and returns the worktree's HEAD.
func wtVerifyWorktree(t *testing.T, e *env, id, head string) string {
	t.Helper()
	ctx := context.Background()
	st, wt := wtGateStatus(t, e, id)
	if st != "" {
		t.Fatalf("worktree not clean:\n%s", st)
	}
	b, err := os.ReadFile(filepath.Join(wt, "README"))
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "hi\n" {
		t.Fatalf("README = %q, want the committed %q", b, "hi\n")
	}
	now, err := gitx.RevParse(ctx, wt, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if head != "" && now != head {
		t.Fatalf("worktree HEAD = %s, want %s", now, head)
	}
	log, err := gitx.Run(ctx, wt, "log", "--format=%s")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log, "verifier commit") {
		t.Fatalf("the verifier's commit is on the branch:\n%s", log)
	}
	return now
}

// wtVerifyVerdictAttempts returns the attempt numbers of the task's task-verdict events.
func wtVerifyVerdictAttempts(t *testing.T, e *env, id string) []float64 {
	t.Helper()
	var ns []float64
	for _, ev := range e.events(t, id, "task-verdict") {
		n, _ := ev["attempt"].(float64)
		ns = append(ns, n)
	}
	return ns
}

// wtVerifyCheckRerunAlone checks a run where the first verifier run changed the worktree and
// the second passed cleanly.
func wtVerifyCheckRerunAlone(t *testing.T, e *env, id string, out Outcome) {
	t.Helper()
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier verifier", got)
	}
	if got := wtVerifyVerdictAttempts(t, e, id); len(got) != 1 || got[0] != 2 {
		t.Fatalf("task-verdict attempts = %v, want only the second verifier run (attempt 2)", got)
	}
	if evs := e.events(t, id, "attempt-findings"); len(evs) != 0 {
		t.Fatalf("findings were recorded for the changing verifier: %v", evs)
	}
	wtVerifyWorktree(t, e, id, out.HeadSHA)
}

func TestWorktreeVerifyEditingVerifierIsRerunAlone(t *testing.T) {
	t.Parallel()
	e := wtVerifySetup(t, "vedit", nil, wtVerifyEditing("pass"), verdict("pass"))
	out := e.run(t, "vedit")
	wtVerifyCheckRerunAlone(t, e, "vedit", out)
	if !strings.Contains(e.out.String(), "the verifier modified files: README") {
		t.Fatalf("output lacks the modified-files reason:\n%s", e.out)
	}
}

func TestWorktreeVerifyCommittingVerifierIsRerunAlone(t *testing.T) {
	t.Parallel()
	e := wtVerifySetup(t, "vcommit", nil, wtVerifyCommitting(), verdict("pass"))
	out := e.run(t, "vcommit")
	wtVerifyCheckRerunAlone(t, e, "vcommit", out)
	if b := e.branchHead(t, "vcommit"); b != out.HeadSHA {
		t.Fatalf("branch head = %s, want the verified head %s", b, out.HeadSHA)
	}
	if !strings.Contains(e.out.String(), "the verifier moved HEAD from") || !strings.Contains(e.out.String(), "README") {
		t.Fatalf("output lacks the moved-HEAD reason naming README:\n%s", e.out)
	}
}

func TestVerifierModifiedFilesFindingsNeverReachImplementer(t *testing.T) {
	t.Parallel()
	e := wtVerifySetup(t, "vfail", nil, wtVerifyEditing("fail", "SECRET-FINDING"), verdict("pass"))
	out := e.run(t, "vfail")
	wtVerifyCheckRerunAlone(t, e, "vfail", out)
	if e.findingsMention(t, "vfail", "SECRET-FINDING") {
		t.Fatal("the changing verifier's finding was recorded")
	}
}

func TestVerifierModifiedFilesTwiceBlocksInVerify(t *testing.T) {
	t.Parallel()
	e := wtVerifySetup(t, "vtwice", nil, wtVerifyEditing("pass"), wtVerifyEditing("pass"), verdict("pass"))
	out := e.run(t, "vtwice")
	if out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	tk, err := e.p.Store.GetTask(context.Background(), "vtwice")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.Phase != store.PhaseVerify {
		t.Fatalf("task = %s in phase %s, want blocked in verify", tk.Status, tk.Phase)
	}
	if !strings.Contains(out.Reason, "the verifier modified files: README") {
		t.Fatalf("reason = %q, want the modified-files reason", out.Reason)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier verifier", got)
	}
	if got := wtVerifyVerdictAttempts(t, e, "vtwice"); len(got) != 0 {
		t.Fatalf("task-verdict attempts = %v, want none", got)
	}
	if evs := e.events(t, "vtwice", "attempt-findings"); len(evs) != 0 {
		t.Fatalf("findings were recorded for the changing verifier: %v", evs)
	}
	wtVerifyWorktree(t, e, "vtwice", e.branchHead(t, "vtwice"))
}

func TestWorktreeVerifyBuildOutputsAreIgnored(t *testing.T) {
	t.Parallel()
	s := verdict("pass")
	s.Files = map[string]string{"coverage.out": "cov\n", "out/x": "o\n"}
	e := wtVerifySetup(t, "vbuilt", func(c *config.Config) {
		c.BuildOutputs = []string{"coverage.out"}
		c.IgnoredPaths = []string{"out/"}
	}, s)
	out := e.run(t, "vbuilt")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if got := vrtRoles(e, 0); got != "implementer verifier" {
		t.Fatalf("runner calls = %s, want implementer verifier", got)
	}
	wt := wtVerifyWorktreeDir(t, e, "vbuilt")
	for _, f := range []string{"coverage.out", "out/x"} {
		if _, err := os.Stat(filepath.Join(wt, f)); !os.IsNotExist(err) {
			t.Errorf("%s still in the worktree: %v", f, err)
		}
	}
	wtVerifyWorktree(t, e, "vbuilt", out.HeadSHA)
}

// wtVerifyWorktreeDir returns the task's worktree directory.
func wtVerifyWorktreeDir(t *testing.T, e *env, id string) string {
	t.Helper()
	_, wt := wtGateStatus(t, e, id)
	return wt
}
