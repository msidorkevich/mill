package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
)

// crossGoalPlan is a single-task goal whose task adds file in dir.
func crossGoalPlan(name, file string) string {
	return fmt.Sprintf(`{"goal": %q, "assumptions": [], "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "add %s", "acceptance": ["exists"],
   "checks": ["test -f %s"], "owns": [%q], "depends_on": [], "size": "S"}]}`, name, file, file, file)
}

func crossGoalScript(goal, file, body string) string {
	return fmt.Sprintf(`"%s/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {%q: %q}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`, goal, file, body)
}

// crossGoalRepo has verified single-task goals: g1 adds Helper in p/h1.go, g2 adds Helper in
// p/h2.go (clashes with g1, same package), g3 adds q/other.go (touches no shared path).
func crossGoalRepo(t *testing.T, clash bool) (root, bare string) {
	t.Helper()
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go not installed")
	}
	root = gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "go build ./..."
max_attempts = 1
max_parallel = 3
worktree_root = "` + t.TempDir() + `"
env_allow = ["GOCACHE", "GOPATH", "GOMODCACHE", "GOROOT", "GOTOOLCHAIN"]
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	g2body := "package p\n\nfunc Other2() {}\n"
	if clash {
		g2body = "package p\n\nfunc Helper() {}\n"
	}
	script := "{\"tasks\": {" + strings.Join([]string{
		crossGoalScript("g1", "p/h1.go", "package p\n\nfunc Helper() {}\n"),
		crossGoalScript("g2", "p/h2.go", g2body),
		crossGoalScript("g3", "q/other.go", "package q\n\nfunc Other() {}\n"),
	}, ",") + "}}"
	files := map[string]string{
		project.PathsAt(root).Config:       cfg,
		filepath.Join(root, "script.json"): script,
		filepath.Join(root, "go.mod"):      "module example.com/p\n\ngo 1.21\n",
		filepath.Join(root, "p", "p.go"):   "package p\n",
		filepath.Join(root, "q", "q.go"):   "package q\n",
	}
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	for i, f := range []string{"p/h1.go", "p/h2.go", "q/other.go"} {
		g := fmt.Sprintf("g%d", i+1)
		if r := run(t, root, nil, "plan", "--file", writePlan(t, crossGoalPlan(g, f))); r.code != ExitOK {
			t.Fatalf("plan %s: %+v", g, r)
		}
		if r := run(t, root, nil, "plan", "approve", g); r.code != ExitOK {
			t.Fatalf("plan approve %s: %+v", g, r)
		}
		if r := groupBRun(t, root, "run", g); r.code != ExitOK {
			t.Fatalf("run %s: %+v", g, r)
		}
	}
	return root, addRemote(t, root)
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestApproveSingleTaskGoalHeldBackByOverlappingTaskOfOtherGoal(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := crossGoalRepo(t, true)

	r := groupBRun(t, root, "review", "approve", "--goal", "g2")
	if r.code == ExitOK {
		t.Fatalf("approve --goal g2 exited 0 though it conflicts with g1/a: %+v", r)
	}
	if !strings.Contains(r.stderr, "g1/a") || !strings.Contains(r.stderr, "g2/a") || !strings.Contains(r.stderr, "goal g1") {
		t.Errorf("stderr does not name g1/a as the conflicting task:\n%s", r.stderr)
	}
	refs := remoteRefs(t, bare)
	for _, id := range []string{"g1/a", "g2/a", "g3/a"} {
		if refs["refs/heads/review/"+id] != "" {
			t.Errorf("%s was published: %v", id, refs)
		}
	}
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestApproveSingleTaskGoalPublishesOnlyItsOwnTasksWhenCrossGoalCheckIsGreen(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := crossGoalRepo(t, false)

	r := groupBRun(t, root, "review", "approve", "--goal", "g2")
	if r.code != ExitOK {
		t.Fatalf("approve --goal g2: %+v", r)
	}
	if _, ok, err := openTestStore(t, root).LatestEvent(context.Background(), "combined-checked"); err != nil || !ok {
		t.Errorf("no combined check ran for the overlapping g1/a (err %v)", err)
	}
	refs := remoteRefs(t, bare)
	if refs["refs/heads/review/g2/a"] == "" {
		t.Errorf("review/g2/a not published: %v", refs)
	}
	for _, id := range []string{"g1/a", "g3/a"} {
		if refs["refs/heads/review/"+id] != "" {
			t.Errorf("%s was published by approving g2: %v", id, refs)
		}
	}
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestApproveSingleTaskGoalRunsNoCombinedCheckWithoutOverlap(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := crossGoalRepo(t, true)

	r := groupBRun(t, root, "review", "approve", "--goal", "g3")
	if r.code != ExitOK {
		t.Fatalf("approve --goal g3: %+v", r)
	}
	if _, ok, err := openTestStore(t, root).LatestEvent(context.Background(), "combined-checked"); err != nil || ok {
		t.Errorf("a combined check ran though g3/a overlaps nothing (ok %v, err %v)", ok, err)
	}
	if remoteRefs(t, bare)["refs/heads/review/g3/a"] == "" {
		t.Errorf("review/g3/a not published")
	}
}
