package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

type psrDoc struct {
	Order []struct {
		ID        string   `json:"id"`
		DependsOn []string `json:"depends_on"`
	} `json:"order"`
}

// psrShow runs `mill plan show g1 --json` and returns the task ids in order and the deps by id.
func psrShow(t *testing.T, root string) ([]string, map[string][]string) {
	t.Helper()
	r := run(t, root, nil, "plan", "show", "g1", "--json")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	var d psrDoc
	if err := json.Unmarshal([]byte(r.stdout), &d); err != nil {
		t.Fatalf("plan show --json: %v\n%s", err, r.stdout)
	}
	var ids []string
	deps := map[string][]string{}
	for _, tk := range d.Order {
		ids = append(ids, tk.ID)
		deps[tk.ID] = tk.DependsOn
	}
	return ids, deps
}

func TestPlanShowListsTasksAndDependenciesAddedAfterApproval(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `["b"]`, `["d.txt"]`))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	if err := openTestStore(t, root).AddTaskDeps(context.Background(), "g1/a", []string{"g1/d"}); err != nil {
		t.Fatal(err)
	}
	ids, deps := psrShow(t, root)
	if strings.Join(ids, ",") == "" || !strings.Contains(","+strings.Join(ids, ",")+",", ",d,") {
		t.Fatalf("added task d missing: %v", ids)
	}
	if strings.Join(deps["d"], ",") != "b" {
		t.Fatalf("deps of d = %v, want [b]", deps["d"])
	}
	if !strings.Contains(","+strings.Join(deps["a"], ",")+",", ",d,") {
		t.Fatalf("deps of a = %v, want d added", deps["a"])
	}
	// d runs before a in the shown order.
	pos := map[string]int{}
	for i, id := range ids {
		pos[id] = i
	}
	if pos["d"] > pos["a"] {
		t.Fatalf("order %v: d must precede a", ids)
	}
}

func TestPlanShowOfApprovedGoalWithCorruptStoredPlanShowsRows(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	if r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `["b"]`, `["d.txt"]`)); r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	s := openTestStore(t, root)
	if _, err := s.DB().ExecContext(context.Background(), `UPDATE goals SET plan = ? WHERE id = ?`, "{not json", "g1"); err != nil {
		t.Fatal(err)
	}
	ids, deps := psrShow(t, root)
	if len(ids) != 4 || strings.Join(deps["d"], ",") != "b" {
		t.Fatalf("tasks %v deps %v, want a b c d with d depending on b", ids, deps)
	}
	if r := run(t, root, nil, "plan", "show", "g1"); r.code != ExitOK {
		t.Fatalf("text plan show: %+v", r)
	}
}
