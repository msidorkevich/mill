package cli

import (
	"context"
	"strings"
	"testing"
)

func gspDraft(t *testing.T) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	return root
}

func TestGoalShowPlannedListsDraftTasks(t *testing.T) {
	t.Parallel()
	root := gspDraft(t)
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	for _, want := range []string{
		"Planned tasks (not created until `mill plan approve g1`):",
		"ID", "SIZE", "MODEL", "DEPENDS ON", "EST. COST", "TITLE",
		"First", "Second", "Estimated cost:",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "no tasks yet") {
		t.Errorf("draft output still says no tasks yet:\n%s", r.stdout)
	}
	// The test config prices sonnet, so each S task costs the range `mill plan show` prints.
	want := map[string][]string{
		"a": {"a", "S", "sonnet", "-", "$0.72–$7.20", "First"},
		"b": {"b", "S", "sonnet", "a", "$0.72–$7.20", "Second"},
	}
	for id, fields := range want {
		row := gspRow(r.stdout, id)
		if got := strings.Fields(row); strings.Join(got, "|") != strings.Join(fields, "|") {
			t.Errorf("row of %s = %q, want fields %q", id, got, fields)
		}
	}
	if !strings.Contains(r.stdout, "\nEstimated cost: $1.44–$14.40\n") {
		t.Errorf("output lacks total line %q:\n%s", "Estimated cost: $1.44–$14.40", r.stdout)
	}
}

// gspRow returns the line of the planned-tasks table whose ID column is id.
func gspRow(out, id string) string {
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 0 && f[0] == id {
			return l
		}
	}
	return ""
}

func TestGoalShowPlannedLeavesApprovedGoalUnchanged(t *testing.T) {
	t.Parallel()
	root := gspDraft(t)
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	if strings.Contains(r.stdout, "Planned tasks") || !strings.Contains(r.stdout, "ATTEMPTS") {
		t.Errorf("approved output changed:\n%s", r.stdout)
	}
}

func TestGoalShowPlannedUnreadablePlanFails(t *testing.T) {
	t.Parallel()
	root := gspDraft(t)
	s := openTestStore(t, root)
	if _, err := s.DB().ExecContext(context.Background(), `UPDATE goals SET plan = ? WHERE id = ?`, "{not json", "g1"); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code == ExitOK || !strings.Contains(r.stderr, "mill plan edit g1") {
		t.Fatalf("got %+v, want non-zero exit naming mill plan edit g1", r)
	}
}
