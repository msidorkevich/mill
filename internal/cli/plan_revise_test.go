package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
)

// prvPlan is a one-task plan whose only check is check.
func prvPlan(check string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "do a", "acceptance": ["a works"],
   "checks": ["` + check + `"], "owns": ["a.go"], "depends_on": [], "size": "S"}]}`
}

// prvRepo is a repo with the Go toolchain rules and a fake planner answering with outputs.
func prvRepo(t *testing.T, outputs ...string) string {
	t.Helper()
	root := plannerRepo(t, outputs...)
	cfg := planGoToolchainConfig + "[runner]\nkind = \"fake\"\nfake_script = \"script.json\"\n"
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

const prvBroadWarning = "is a broad test run (matches broad_checks)"

func TestPlanGoalReportsKeptRevisionForBroadChecks(t *testing.T) {
	t.Parallel()
	root := prvRepo(t, prvPlan("go test ./pkg/"), prvPlan("go test -run TestA ./pkg/"))
	r := run(t, root, nil, "plan", "add a greeting")
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	revised := "The plan was revised once for broad task checks."
	if !strings.Contains(r.stdout, revised) || strings.Contains(r.stdout, "rejected") {
		t.Errorf("want the revised line only:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, prvBroadWarning) || strings.Contains(r.stdout, "warning:") {
		t.Errorf("revised plan still warns:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "in 2 agent call(s)") {
		t.Errorf("cost line does not count both calls:\n%s", r.stdout)
	}
	if s := run(t, root, nil, "plan", "show", "g1"); !strings.Contains(s.stdout, "go test -run TestA ./pkg/") {
		t.Errorf("draft goal does not hold the revised plan:\n%s", s.stdout)
	}
}

func TestPlanGoalReportsRejectedRevisionAndKeepsWarnings(t *testing.T) {
	t.Parallel()
	root := prvRepo(t, prvPlan("go test ./pkg/"), invalidPlan)
	r := run(t, root, nil, "plan", "add a greeting")
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	rejected := "The planner's revision for broad task checks was rejected; kept the first plan:\n  - "
	if !strings.Contains(r.stdout, rejected) {
		t.Errorf("missing the rejected note with indented problems:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "was revised once") {
		t.Errorf("reports a kept revision:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "warning:") || !strings.Contains(r.stdout, prvBroadWarning) {
		t.Errorf("missing the broad-check warning:\n%s", r.stdout)
	}
	if strings.Index(r.stdout, "The planner's revision") > strings.Index(r.stdout, "warning:") {
		t.Errorf("rejected note comes after the warning:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "in 2 agent call(s)") {
		t.Errorf("cost line does not count both calls:\n%s", r.stdout)
	}
}

func TestPlanGoalWithoutBroadCheckMakesOneCallAndNoRevisionLine(t *testing.T) {
	t.Parallel()
	root := prvRepo(t, prvPlan("go test -run TestA ./pkg/"))
	r := run(t, root, nil, "plan", "add a greeting")
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if strings.Contains(r.stdout, "broad task checks") || strings.Contains(r.stdout, "warning:") {
		t.Errorf("unexpected revision line or warning:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "in 1 agent call(s)") {
		t.Errorf("cost line:\n%s", r.stdout)
	}
}
