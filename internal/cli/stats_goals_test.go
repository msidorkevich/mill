package cli

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// statsGoalsSeed creates goal g1 with one task that has an implementer attempt ($2, 100 tokens)
// and a verifier attempt ($1, 50 tokens).
func statsGoalsSeed(t *testing.T, root string) {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	sp := taskspec.Spec{ID: "a", Title: "a", Kind: "implement", Spec: "s", Size: "S", Complexity: "low"}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Tasks: []taskspec.Spec{sp}}); err != nil {
		t.Fatal(err)
	}
	id := store.TaskID(g.ID, "a")
	for _, a := range []struct {
		role   string
		tokens int64
		cost   float64
	}{{store.RoleImplementer, 100, 2}, {"verifier", 50, 1}} {
		aid, err := s.StartAttemptOrigin(ctx, id, 1, a.role, store.OriginRun)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, aid, "ok", budget.Usage{InputTokens: a.tokens, CostUSD: a.cost}, false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

func statsGoalsKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestStatsGoalsPrintsOneRowPerGoalAndTotal(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	statsGoalsSeed(t, root)
	r := run(t, root, nil, "stats", "goals")
	if r.code != ExitOK {
		t.Fatalf("stats goals: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 3 {
		t.Fatalf("want header, goal row and total row, got:\n%s", r.stdout)
	}
	for _, h := range []string{"GOAL", "IMPL TOK", "IMPL $", "VERIFY TOK", "VERIFY $", "KEEPER TOK", "KEEPER $", "KEEPER %", "RESTACKS", "COMBINED", "CI FIXES", "OPS"} {
		if !strings.Contains(lines[0], h) {
			t.Errorf("header %q lacks %q", lines[0], h)
		}
	}
	want := "g1 100 2.00 50 1.00 0 0.00 0% 0 0 0 0"
	if got := strings.Join(strings.Fields(lines[1]), " "); got != want {
		t.Errorf("goal row = %q, want %q", got, want)
	}
	if got := strings.Join(strings.Fields(lines[2]), " "); got != strings.Replace(want, "g1", "total", 1) {
		t.Errorf("total row = %q", got)
	}
}

func TestStatsGoalsJSONFieldSetIsPinned(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	statsGoalsSeed(t, root)
	r := run(t, root, nil, "stats", "goals", "--json")
	if r.code != ExitOK {
		t.Fatalf("stats goals --json: %+v", r)
	}
	var doc struct {
		Schema string           `json:"schema"`
		Goals  []store.GoalStat `json:"goals"`
		Total  store.GoalStat   `json:"total"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("%v: %s", err, r.stdout)
	}
	if doc.Schema != "mill/stats-goals@1" || len(doc.Goals) != 1 || doc.Goals[0].Goal != "g1" ||
		doc.Goals[0].ImplementerUSD != 2 || doc.Goals[0].VerifierTokens != 50 || doc.Total.Goal != "total" || doc.Total.TotalUSD != 3 {
		t.Fatalf("doc = %+v", doc)
	}

	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(statsGoalsKeys(raw), ","), "goals,schema,total"; got != want {
		t.Errorf("top-level keys = %s, want %s", got, want)
	}
	var goals []map[string]json.RawMessage
	if err := json.Unmarshal(raw["goals"], &goals); err != nil || len(goals) != 1 {
		t.Fatalf("goals = %s (%v)", raw["goals"], err)
	}
	wantKeys := []string{"ci_fixes", "combined_checks", "goal", "implementer_tokens", "implementer_usd",
		"keeper_share", "keeper_tokens", "keeper_usd", "ops", "ops_counts", "restacks", "total_tokens", "total_usd",
		"verifier_tokens", "verifier_usd"}
	if got := strings.Join(statsGoalsKeys(goals[0]), ","); got != strings.Join(wantKeys, ",") {
		t.Errorf("goal keys = %s\nwant %s", got, strings.Join(wantKeys, ","))
	}
}

func TestStatsGoalsEmptyStorePrintsMessage(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	r := run(t, root, nil, "stats", "goals")
	if r.code != ExitOK || strings.TrimSpace(r.stdout) != "no goals with attempts yet" {
		t.Fatalf("stats goals on empty store: %+v", r)
	}
	r = run(t, root, nil, "stats", "goals", "--json")
	if r.code != ExitOK || !strings.Contains(r.stdout, `"goals": []`) {
		t.Fatalf("stats goals --json on empty store: %+v", r)
	}
}

func TestStatsGoalsHelpListsEverySubcommand(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "stats", "--help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill stats goals") || !strings.Contains(r.stdout, "mill stats models") ||
		!strings.Contains(r.stdout, "mill stats ops") {
		t.Fatalf("stats --help: %+v", r)
	}
}
