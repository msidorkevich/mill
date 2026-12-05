package cli

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// needsDraftPlan is goal g2: planned but not approved, so it awaits approval.
const needsDraftPlan = `{
  "goal": "Draft",
  "assumptions": [],
  "tasks": [
    {"id": "x", "title": "X", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["x.txt"], "depends_on": [], "size": "S"}
  ]
}`

// needsRepo is goalRepo (the fan-in plan approved as g1) with a draft g2, g1/a verified and g1/b
// published with PR #7 onto the base. Needing you: approve g2's plan, approve g1/a, merge #7.
func needsRepo(t *testing.T) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, needsDraftPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	setStatus(t, root, "g1/a", store.TaskVerified)
	wavesTPublish(t, root, "g1/b", "main", "https://example.test/pr/7")
	return root
}

// needsDocument decodes the document of mill needs --json.
type needsDocument struct {
	Schema string       `json:"schema"`
	Items  []needs.Item `json:"items"`
}

func TestNeedsTextListsEachItemOnItsLine(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	want := [][]string{
		{"g2", "g2 — approve the plan", "mill plan approve g2"},
		{"g1", "g1/a — approve for publishing", "mill review approve g1/a"},
		{"g1", "g1/b — merge #7 first", "mill sync"},
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(want), r.stdout)
	}
	for i, parts := range want {
		for _, p := range parts {
			if !strings.Contains(lines[i], p) {
				t.Errorf("line %d %q lacks %q", i, lines[i], p)
			}
		}
	}
	if r.stderr != "" {
		t.Errorf("stderr = %q, want empty", r.stderr)
	}
}

func TestNeedsJSONDocumentHasSchemaAndSnakeCaseItems(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if doc.Schema != "mill/needs@1" {
		t.Errorf("schema = %q, want mill/needs@1", doc.Schema)
	}
	want := []needs.Item{
		{Kind: needs.KindApprovePlan, GoalID: "g2", Title: "Draft", What: "approve the plan",
			Command: "mill plan approve g2", Key: "A"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/a", Title: "A", What: "approve for publishing",
			Command: "mill review approve g1/a", Key: "a"},
		{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/b", Title: "B", What: "merge #7 first", Command: "mill sync", Key: "m",
			PRURL: "https://example.test/pr/7", CI: needs.CINone, Round: 1},
	}
	if !reflect.DeepEqual(doc.Items, want) {
		t.Fatalf("items:\n got %+v\nwant %+v", doc.Items, want)
	}
	// The merge item carries every optional field; its keys are snake_case.
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kind", "goal_id", "task_id", "title", "what", "command", "key", "pr_url", "ci", "round"} {
		if _, ok := raw.Items[2][k]; !ok {
			t.Errorf("merge item lacks key %q: %s", k, r.stdout)
		}
	}
}

func TestNeedsTextShowsTaskDashWhat(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	for _, want := range []string{
		"g1     g1/a — approve for publishing  ->  mill review approve g1/a\n",
		"g2     g2 — approve the plan  ->  mill plan approve g2\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	// The titles stay in the JSON document only.
	for _, title := range []string{`"A"`, "Draft"} {
		if strings.Contains(r.stdout, title) {
			t.Errorf("stdout shows the title %s:\n%s", title, r.stdout)
		}
	}
}

func TestNeedsEmptyPrintsNothingNeedsYou(t *testing.T) {
	t.Parallel()
	// Goal g1 is approved with nothing run: its tasks are queued, so nothing needs the operator.
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || r.stdout != "Nothing needs you.\n" {
		t.Fatalf("needs: %+v", r)
	}
	r = run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if doc.Schema != "mill/needs@1" || doc.Items == nil || len(doc.Items) != 0 {
		t.Fatalf("document = %+v, want schema mill/needs@1 with an empty items array\n%s", doc, r.stdout)
	}
	if !strings.Contains(r.stdout, `"items": []`) {
		t.Errorf("items is not an empty array: %s", r.stdout)
	}
}

func TestNeedsGoalFlagListsOnlyThatGoal(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs --goal g1: %+v", r)
	}
	if strings.Contains(r.stdout, "g2") {
		t.Errorf("needs --goal g1 lists g2:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "mill review approve g1/a") || !strings.Contains(r.stdout, "mill sync") {
		t.Errorf("needs --goal g1 lacks g1's items:\n%s", r.stdout)
	}
}

func TestNeedsUnknownGoalHintsGoalList(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--goal", "g9")
	if r.code != ExitError {
		t.Fatalf("exit = %d, want %d: %+v", r.code, ExitError, r)
	}
	if r.stdout != "" {
		t.Errorf("stdout = %q, want empty", r.stdout)
	}
	if !strings.Contains(r.stderr, "g9") || !strings.Contains(r.stderr, "mill goal list") {
		t.Errorf("stderr = %q, want the goal and a hint to `mill goal list`", r.stderr)
	}
}

func TestNeedsUnexpectedArgsExitUsage(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "extra")
	if r.code != ExitUsage {
		t.Fatalf("exit = %d, want %d: %+v", r.code, ExitUsage, r)
	}
	if !strings.Contains(r.stderr, "unexpected arguments: extra") {
		t.Errorf("stderr = %q, want the unexpected argument", r.stderr)
	}
}
