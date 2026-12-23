package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// closedListRepo creates three goals in a fresh repo: g1 landed, g2 dropped and g3 open.
func closedListRepo(t *testing.T) string {
	t.Helper()
	root := planRepo(t)
	for _, body := range []string{validPlan, overlapPlan, validPlan} {
		if r := run(t, root, nil, "plan", "--file", writePlan(t, body)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
	}
	s := openTestStore(t, root)
	if err := s.SetGoalStatus(context.Background(), "g1", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(context.Background(), "g2", store.GoalDropped, ""); err != nil {
		t.Fatal(err)
	}
	return root
}

// textGoalIDs returns the goal ids in the first column of a `goal list` text table.
func textGoalIDs(out string) []string {
	var ids []string
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && strings.HasPrefix(f[0], "g") {
			ids = append(ids, f[0])
		}
	}
	return ids
}

// jsonGoalIDs returns the goal ids of a `goal list --json` document.
func jsonGoalIDs(t *testing.T, out string) []string {
	t.Helper()
	var doc struct {
		Schema string
		Goals  []struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("goal list --json: %v\n%s", err, out)
	}
	if doc.Schema != "mill/goal-list@1" {
		t.Fatalf("schema = %q", doc.Schema)
	}
	var ids []string
	for _, g := range doc.Goals {
		ids = append(ids, g.ID)
	}
	return ids
}

func sameIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestGoalListHidesLandedAndDroppedGoals(t *testing.T) {
	t.Parallel()
	root := closedListRepo(t)
	r := run(t, root, nil, "goal", "list")
	if r.code != ExitOK {
		t.Fatalf("goal list: %+v", r)
	}
	if got := textGoalIDs(r.stdout); !sameIDs(got, "g3") {
		t.Errorf("goal list shows %v, want only g3:\n%s", got, r.stdout)
	}
}

func TestGoalListAllShowsLandedAndDroppedGoals(t *testing.T) {
	t.Parallel()
	root := closedListRepo(t)
	r := run(t, root, nil, "goal", "list", "--all")
	if r.code != ExitOK {
		t.Fatalf("goal list --all: %+v", r)
	}
	if got := textGoalIDs(r.stdout); !sameIDs(got, "g1", "g2", "g3") {
		t.Errorf("goal list --all shows %v, want g1, g2 and g3:\n%s", got, r.stdout)
	}
}

func TestGoalListJSONHidesClosedGoalsUnlessAll(t *testing.T) {
	t.Parallel()
	root := closedListRepo(t)
	r := run(t, root, nil, "goal", "list", "--json")
	if r.code != ExitOK {
		t.Fatalf("goal list --json: %+v", r)
	}
	if got := jsonGoalIDs(t, r.stdout); !sameIDs(got, "g3") {
		t.Errorf("goal list --json has %v, want only g3:\n%s", got, r.stdout)
	}
	r = run(t, root, nil, "goal", "list", "--json", "--all")
	if r.code != ExitOK {
		t.Fatalf("goal list --json --all: %+v", r)
	}
	if got := jsonGoalIDs(t, r.stdout); !sameIDs(got, "g1", "g2", "g3") {
		t.Errorf("goal list --json --all has %v, want g1, g2 and g3:\n%s", got, r.stdout)
	}
}

func TestGoalUsageMentionsAllFlag(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	r := run(t, root, nil, "goal", "--help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill goal list [--all] [--json]") {
		t.Errorf("goal --help: %+v", r)
	}
}
