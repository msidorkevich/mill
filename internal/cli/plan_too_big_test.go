package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

// tooBigTask is one plan task with the given id, size and complexity and a narrow check.
func tooBigTask(id, size, complexity string) string {
	return `{"id": "` + id + `", "title": "T ` + id + `", "kind": "implement", "spec": "do ` + id + `",
   "acceptance": ["` + id + ` works"], "checks": ["go test -run Test` + id + ` ./pkg/"], "owns": ["` + id + `.go"],
   "depends_on": [], "size": "` + size + `", "complexity": "` + complexity + `", "complexity_reason": "why"}`
}

// tooBigPlan wraps tasks into a plan document.
func tooBigPlan(tasks ...string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [` + strings.Join(tasks, ",") + `]}`
}

const tooBigWarning = `task "big" is too big`

func TestPlanShowListsTooBigWarningKeptAfterRevision(t *testing.T) {
	t.Parallel()
	p := tooBigPlan(tooBigTask("big", "M", "high"))
	root := prvRepo(t, p, p)
	if r := run(t, root, nil, "plan", "add a greeting"); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}

	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	_, section, ok := strings.Cut(r.stdout, "\nWarnings:\n")
	if !ok || !strings.Contains(section, "  - "+tooBigWarning) {
		t.Errorf("plan show has no too-big line under Warnings:\n%s", r.stdout)
	}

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
	found := false
	for _, w := range doc.Warnings {
		if strings.Contains(w, tooBigWarning) {
			found = true
		}
	}
	if !found {
		t.Errorf("warnings = %q, want one containing %q", doc.Warnings, tooBigWarning)
	}
}

func TestPlanSplitOnRevisionShowsSplitTasksAndNoTooBigWarning(t *testing.T) {
	t.Parallel()
	root := prvRepo(t,
		tooBigPlan(tooBigTask("big", "M", "high")),
		tooBigPlan(tooBigTask("big1", "S", "high"), tooBigTask("big2", "S", "medium")))
	if r := run(t, root, nil, "plan", "add a greeting"); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}

	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("plan show: %+v", r)
	}
	for _, id := range []string{"big1", "big2"} {
		if !strings.Contains(r.stdout, id+": T "+id) {
			t.Errorf("plan show does not list task %s:\n%s", id, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "too big") || strings.Contains(r.stdout, "Warnings:") {
		t.Errorf("plan show warns about a split plan:\n%s", r.stdout)
	}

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
	if len(doc.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", doc.Warnings)
	}
}
