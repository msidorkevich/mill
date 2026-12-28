package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// pwoWarning is the start of the workflow-owner warning for task "w".
const pwoWarning = `task "w" owns workflow files (.github/workflows/)`

// pwoPlan is a draft plan whose task w owns a file under .github/workflows/.
const pwoPlan = `{
  "goal": "Add CI",
  "assumptions": [],
  "tasks": [
    {"id": "w", "title": "Workflow", "kind": "implement", "spec": "do w", "acceptance": ["w works"],
     "checks": ["true"], "owns": [".github/workflows/**"], "depends_on": [], "size": "S"}
  ]
}`

// pwoRepo makes a repo with a draft goal g1 from pwoPlan. forgeWorkflowPush, when not empty,
// is written as the top-level forge_workflow_push key of .mill/config.toml.
func pwoRepo(t *testing.T, forgeWorkflowPush string) string {
	t.Helper()
	root := planRepo(t)
	if forgeWorkflowPush != "" {
		path := filepath.Join(root, ".mill", "config.toml")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		line := "forge_workflow_push = \"" + forgeWorkflowPush + "\"\n"
		if err := os.WriteFile(path, []byte(line+string(data)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, pwoPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	return root
}

// pwoWarningsJSON returns the warnings of plan show g1 --json.
func pwoWarningsJSON(t *testing.T, root string) []string {
	t.Helper()
	j := run(t, root, nil, "plan", "show", "g1", "--json")
	if j.code != ExitOK {
		t.Fatalf("plan show --json: %+v", j)
	}
	var doc struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(j.stdout), &doc); err != nil {
		t.Fatalf("plan show --json is not JSON: %v\n%s", err, j.stdout)
	}
	return doc.Warnings
}

func pwoHasWarning(warnings []string) bool {
	for _, w := range warnings {
		if strings.Contains(w, pwoWarning) {
			return true
		}
	}
	return false
}

func TestPlanWorkflowOwnerApproveWarnsAndStillApproves(t *testing.T) {
	t.Parallel()
	root := pwoRepo(t, "")
	r := run(t, root, nil, "plan", "approve", "g1")
	if r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if !strings.Contains(r.stdout, "warning: "+pwoWarning) {
		t.Errorf("approve does not warn about the workflow owner:\n%s", r.stdout)
	}
	ctx := context.Background()
	s := openTestStore(t, root)
	g, err := s.GetGoal(ctx, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalApproved {
		t.Errorf("goal g1 status = %s, want %s: the warning must not refuse approval", g.Status, store.GoalApproved)
	}
	if _, err := s.GetTask(ctx, store.TaskID("g1", "w")); err != nil {
		t.Errorf("approval did not create task g1/w: %v", err)
	}
}

func TestPlanWorkflowOwnerShowTextAndJSONWarn(t *testing.T) {
	t.Parallel()
	root := pwoRepo(t, "")
	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	_, section, ok := strings.Cut(r.stdout, "\nWarnings:\n")
	if !ok || !strings.Contains(section, "  - "+pwoWarning) {
		t.Errorf("plan show does not list the workflow owner under Warnings:\n%s", r.stdout)
	}
	if !pwoHasWarning(pwoWarningsJSON(t, root)) {
		t.Errorf("plan show --json warnings lack the workflow owner: %q", pwoWarningsJSON(t, root))
	}
}

func TestPlanWorkflowOwnerSilentWhenForgeMayPushWorkflows(t *testing.T) {
	t.Parallel()
	root := pwoRepo(t, "yes")
	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	if strings.Contains(r.stdout, pwoWarning) {
		t.Errorf("plan show warns with forge_workflow_push = \"yes\":\n%s", r.stdout)
	}
	if pwoHasWarning(pwoWarningsJSON(t, root)) {
		t.Errorf("plan show --json warns with forge_workflow_push = \"yes\": %q", pwoWarningsJSON(t, root))
	}
	a := run(t, root, nil, "plan", "approve", "g1")
	if a.code != ExitOK {
		t.Fatalf("approve: %+v", a)
	}
	if strings.Contains(a.stdout, pwoWarning) {
		t.Errorf("approve warns with forge_workflow_push = \"yes\":\n%s", a.stdout)
	}
}
