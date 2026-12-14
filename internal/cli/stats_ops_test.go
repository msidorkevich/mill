package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// statsOpsStore opens the store of the repo at root.
func statsOpsStore(t *testing.T, root string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// statsOpsGoal creates and approves a goal with tasks a and b and returns its id.
func statsOpsGoal(t *testing.T, s *store.Store) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []taskspec.Spec
	for _, id := range []string{"a", "b"} {
		specs = append(specs, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Size: "S", Complexity: "low"})
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Tasks: specs}); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

func statsOpsRecord(t *testing.T, s *store.Store, goal, action, origin, task, detail string) {
	t.Helper()
	if err := s.RecordOperatorAction(context.Background(), goal, action, origin, task, detail); err != nil {
		t.Fatal(err)
	}
}

// statsOpsMarkLegacy marks goal as created before interventions were recorded.
func statsOpsMarkLegacy(t *testing.T, s *store.Store, goal string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE goals SET ops_recorded = 0 WHERE id = ?`, goal); err != nil {
		t.Fatal(err)
	}
}

func fields(line string) string { return strings.Join(strings.Fields(line), " ") }

func TestStatsGoalsShowsOpsColumnAndTotal(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	statsGoalsSeed(t, root) // g1, with attempts
	statsGoalsSeed(t, root) // g2, with attempts
	s := statsOpsStore(t, root)
	statsOpsRecord(t, s, "g1", store.OpSync, store.OpOriginCLI, "", "")
	statsOpsRecord(t, s, "g1", store.OpRebase, store.OpOriginDashboard, "g1/a", "")
	statsOpsRecord(t, s, "g2", store.OpReject, store.OpOriginCLI, "g2/a", "")
	edited := taskspec.Spec{ID: "a", Title: "a", Kind: "implement", Spec: "edited", Size: "S", Complexity: "low"}
	if err := s.UpdateGoalTaskSpec(context.Background(), "g2/a", edited); err != nil {
		t.Fatal(err)
	}
	statsOpsMarkLegacy(t, s, "g2") // counts the edit, not the reject

	r := run(t, root, nil, "stats", "goals")
	if r.code != ExitOK {
		t.Fatalf("stats goals: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 4 {
		t.Fatalf("want header, two goal rows and total, got:\n%s", r.stdout)
	}
	if !strings.HasSuffix(fields(lines[0]), "CI FIXES OPS") {
		t.Errorf("header %q does not end with CI FIXES OPS", lines[0])
	}
	want := []string{"g1 100 2.00 50 1.00 0 0.00 0% 0 0 0 2", "g2 100 2.00 50 1.00 0 0.00 0% 0 0 0 1*",
		"total 200 4.00 100 2.00 0 0.00 0% 0 0 0 3*"}
	for i, w := range want {
		if got := fields(lines[i+1]); got != w {
			t.Errorf("row %d = %q, want %q", i+1, got, w)
		}
	}

	r = run(t, root, nil, "stats", "goals", "--json")
	if r.code != ExitOK {
		t.Fatalf("stats goals --json: %+v", r)
	}
	type row struct {
		Goal      string          `json:"goal"`
		Ops       int             `json:"ops"`
		OpsCounts map[string]*int `json:"ops_counts"`
	}
	var doc struct {
		Goals []row `json:"goals"`
		Total row   `json:"total"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("%v: %s", err, r.stdout)
	}
	if len(doc.Goals) != 2 || doc.Goals[0].Ops != 2 || doc.Goals[1].Ops != 1 || doc.Total.Ops != 3 {
		t.Fatalf("ops = %+v", doc)
	}
	count := func(r row, k string) string {
		n, ok := r.OpsCounts[k]
		if !ok {
			return "missing"
		}
		if n == nil {
			return "null"
		}
		return string(rune('0' + *n))
	}
	for _, c := range []struct {
		r    row
		kind string
		want string
	}{
		{doc.Goals[0], store.OpSync, "1"}, {doc.Goals[0], store.OpRebase, "1"}, {doc.Goals[0], store.OpEdit, "0"},
		{doc.Goals[1], store.OpEdit, "1"}, {doc.Goals[1], store.OpReject, "null"}, {doc.Goals[1], store.OpSync, "null"},
		{doc.Total, store.OpSync, "1"}, {doc.Total, store.OpEdit, "1"}, {doc.Total, store.OpReject, "0"},
	} {
		if got := count(c.r, c.kind); got != c.want {
			t.Errorf("%s ops_counts[%s] = %s, want %s", c.r.Goal, c.kind, got, c.want)
		}
	}
	for _, r := range append(doc.Goals, doc.Total) {
		if len(r.OpsCounts) != len(store.OpKinds) {
			t.Errorf("%s ops_counts has %d kinds, want %d", r.Goal, len(r.OpsCounts), len(store.OpKinds))
		}
	}
}

func TestStatsOpsTablePerKind(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	if r := run(t, root, nil, "stats", "ops"); r.code != ExitOK || strings.TrimSpace(r.stdout) != "no goals yet" {
		t.Fatalf("stats ops without goals: %+v", r)
	}
	s := statsOpsStore(t, root)
	var goals []string
	for range 10 {
		goals = append(goals, statsOpsGoal(t, s))
	}
	statsOpsRecord(t, s, "g2", store.OpSync, store.OpOriginCLI, "", "")
	statsOpsRecord(t, s, "g2", store.OpSync, store.OpOriginDashboard, "", "")
	statsOpsRecord(t, s, "g10", store.OpKilled, store.OpOriginCLI, "g10/a", "")
	if r := run(t, root, nil, "task", "drop", "g10/b", "-m", "not needed"); r.code != ExitOK {
		t.Fatalf("task drop: %+v", r)
	}

	r := run(t, root, nil, "stats", "ops")
	if r.code != ExitOK {
		t.Fatalf("stats ops: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if got, want := fields(lines[0]), "GOAL SYNC RETRY EDIT PLAN ADD DROP REBASE HOOK BACK REJECT RUN WATCH KILLED GRANT TOTAL"; got != want {
		t.Errorf("header = %q, want %q", got, want)
	}
	if len(lines) != 12 {
		t.Fatalf("want header, 10 goals and total, got:\n%s", r.stdout)
	}
	for i, g := range goals {
		if got := strings.Fields(lines[i+1])[0]; got != g {
			t.Errorf("row %d is goal %s, want %s (newest last)", i+1, got, g)
		}
	}
	for _, c := range []struct{ line, want string }{
		{lines[2], "g2 2 0 0 0 0 0 0 0 0 0 0 0 0 0 2"},
		{lines[10], "g10 0 0 0 0 0 1 0 0 0 0 0 0 1 0 2"},
		{lines[11], "total 2 0 0 0 0 1 0 0 0 0 0 0 1 0 4"},
	} {
		if got := fields(c.line); got != c.want {
			t.Errorf("row = %q, want %q", got, c.want)
		}
	}
	if strings.Contains(r.stdout, "not recorded") {
		t.Errorf("footnote without a legacy goal:\n%s", r.stdout)
	}

	r = run(t, root, nil, "stats", "ops", "--json")
	var doc struct {
		Schema string          `json:"schema"`
		Goals  []store.GoalOps `json:"goals"`
		Total  store.GoalOps   `json:"total"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.code != ExitOK {
		t.Fatalf("stats ops --json: %v: %+v", err, r)
	}
	if doc.Schema != "mill/stats-ops@1" || len(doc.Goals) != 10 || doc.Goals[1].Total != 2 || *doc.Goals[1].Counts[store.OpSync] != 2 ||
		!doc.Goals[1].Recorded || doc.Total.Total != 4 {
		t.Fatalf("doc = %+v", doc)
	}
}

func TestStatsOpsGoalListsInterventions(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	s := statsOpsStore(t, root)
	g := statsOpsGoal(t, s)
	statsOpsRecord(t, s, g, store.OpSync, store.OpOriginCLI, "", "")
	statsOpsRecord(t, s, g, store.OpHookRun, store.OpOriginDashboard, g+"/a", "pre-merge")
	if r := run(t, root, nil, "task", "drop", g+"/b", "-m", "not needed"); r.code != ExitOK {
		t.Fatalf("task drop: %+v", r)
	}

	r := run(t, root, nil, "stats", "ops", "--goal", g)
	if r.code != ExitOK {
		t.Fatalf("stats ops --goal: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	want := []string{
		"sync cli " + g,
		"hook_run dashboard " + g + "/a pre-merge",
		"drop cli " + g + "/b not needed",
	}
	if len(lines) != len(want) {
		t.Fatalf("want %d interventions, got:\n%s", len(want), r.stdout)
	}
	for i, w := range want {
		at, rest, _ := strings.Cut(lines[i], " ")
		ts, err := time.Parse(time.RFC3339, at)
		if err != nil {
			t.Errorf("line %q: time: %v", lines[i], err)
		} else if ts.Format(time.RFC3339) != ts.Local().Format(time.RFC3339) {
			t.Errorf("line %q: time is not in local time", lines[i])
		}
		if got := fields(rest); got != w {
			t.Errorf("line %d = %q, want %q", i, got, w)
		}
	}
	if strings.Contains(r.stdout, "not recorded") {
		t.Errorf("footnote on a recorded goal:\n%s", r.stdout)
	}

	r = run(t, root, nil, "stats", "ops", "--goal", g, "--json")
	var doc struct {
		Schema        string `json:"schema"`
		Goal          string `json:"goal"`
		Recorded      bool   `json:"recorded"`
		Interventions []struct {
			Action, Origin, Task, Detail string
			At                           time.Time
		} `json:"interventions"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.code != ExitOK {
		t.Fatalf("stats ops --goal --json: %v: %+v", err, r)
	}
	if doc.Schema != "mill/stats-ops@1" || doc.Goal != g || !doc.Recorded || len(doc.Interventions) != 3 ||
		doc.Interventions[1].Action != store.OpHookRun || doc.Interventions[1].Task != g+"/a" ||
		doc.Interventions[1].Detail != "pre-merge" || doc.Interventions[2].Origin != store.OpOriginCLI || doc.Interventions[0].At.IsZero() {
		t.Fatalf("doc = %+v", doc)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
		t.Fatal(err)
	}
	var first []map[string]json.RawMessage
	if err := json.Unmarshal(raw["interventions"], &first); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(statsGoalsKeys(first[0]), ","); got != "action,at,detail,origin,task" {
		t.Errorf("intervention keys = %s", got)
	}
}

func TestStatsOpsMarksLegacyGoalsNotRecorded(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	s := statsOpsStore(t, root)
	legacy := statsOpsGoal(t, s)
	recorded := statsOpsGoal(t, s)
	statsOpsRecord(t, s, legacy, store.OpSync, store.OpOriginCLI, "", "") // not counted once legacy
	if r := run(t, root, nil, "task", "drop", legacy+"/a", "-m", "not needed"); r.code != ExitOK {
		t.Fatalf("task drop: %+v", r)
	}
	statsOpsMarkLegacy(t, s, legacy)
	statsOpsRecord(t, s, recorded, store.OpSync, store.OpOriginCLI, "", "")

	r := run(t, root, nil, "stats", "ops")
	if r.code != ExitOK {
		t.Fatalf("stats ops: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	want := []string{
		legacy + " - 0 0 0 0 1 - - - - - - - - 1",
		recorded + " 1 0 0 0 0 0 0 0 0 0 0 0 0 0 1",
		"total 1 0 0 0 0 1 0 0 0 0 0 0 0 0 2",
		"",
		opsNotRecordedNote,
	}
	if len(lines) != len(want)+1 {
		t.Fatalf("want header, 2 goals, total and footnote, got:\n%s", r.stdout)
	}
	for i, w := range want {
		if got := fields(lines[i+1]); got != fields(w) {
			t.Errorf("line %d = %q, want %q", i+1, got, w)
		}
	}

	r = run(t, root, nil, "stats", "ops", "--goal", legacy)
	if r.code != ExitOK {
		t.Fatalf("stats ops --goal: %+v", r)
	}
	if !strings.HasSuffix(strings.TrimSpace(r.stdout), "\n\n"+opsNotRecordedNote) || !strings.Contains(r.stdout, "drop") ||
		strings.Contains(r.stdout, "sync") {
		t.Errorf("stats ops --goal %s:\n%s", legacy, r.stdout)
	}
	r = run(t, root, nil, "stats", "ops", "--goal", recorded)
	if r.code != ExitOK || strings.Contains(r.stdout, opsNotRecordedNote) {
		t.Errorf("stats ops --goal %s: %+v", recorded, r)
	}
}

func TestStatsOpsUnknownGoalFails(t *testing.T) {
	t.Parallel()
	root := statsModelsRepo(t)
	r := run(t, root, nil, "stats", "ops", "--goal", "g42")
	if r.code != ExitError || !strings.Contains(r.stderr, "g42") || !strings.Contains(r.stderr, "mill goal list") || r.stdout != "" {
		t.Fatalf("stats ops --goal g42: %+v", r)
	}
	if r := run(t, root, nil, "stats", "--help"); r.code != ExitOK || !strings.Contains(r.stdout, "mill stats ops") {
		t.Fatalf("stats --help does not list ops: %+v", r)
	}
}
