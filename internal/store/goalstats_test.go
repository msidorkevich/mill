package store

import (
	"context"
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
)

// goalStatsGoalTask creates a goal and a task g<n>/<local> belonging to it, with a branch named
// mill/<goal>/<local>, and returns the task id.
func goalStatsGoalTask(t *testing.T, s *Store, local string) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal "+local, nil)
	if err != nil {
		t.Fatal(err)
	}
	id := TaskID(g.ID, local)
	if err := s.CreateTask(ctx, spec(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE tasks SET goal_id = ? WHERE id = ?`, g.ID, id); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, Branch{TaskID: id, Name: "mill/" + id, Base: "master", BaseSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// goalStatsAttempt records a finished attempt that spent tokens (as input) and usd.
func goalStatsAttempt(t *testing.T, s *Store, taskID string, n int, role, origin string, tokens int64, usd float64) {
	t.Helper()
	ctx := context.Background()
	id, err := s.StartAttemptOrigin(ctx, taskID, n, role, origin)
	if err != nil {
		t.Fatal(err)
	}
	u := budget.Usage{InputTokens: tokens, CostUSD: usd}
	if err := s.FinishAttempt(ctx, id, "ok", u, false, "", ""); err != nil {
		t.Fatal(err)
	}
}

func goalStatsEvent(t *testing.T, s *Store, kind, goalID, taskID string, data any) {
	t.Helper()
	if _, err := s.AppendEvent(context.Background(), kind, goalID, taskID, data); err != nil {
		t.Fatal(err)
	}
}

func goalStatsRead(t *testing.T, s *Store) ([]GoalStat, GoalStat) {
	t.Helper()
	rows, total, err := s.GoalStats(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rows, total
}

func TestGoalStatsAttributesCostToImplementerVerifierAndKeeper(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a")
	goalStatsAttempt(t, s, a, 1, RoleImplementer, OriginRun, 10, 1)
	goalStatsAttempt(t, s, a, 1, "verifier", OriginRun, 100, 0.5)
	goalStatsAttempt(t, s, a, 2, RoleImplementer, OriginKeepCIFix, 20, 2)
	goalStatsAttempt(t, s, a, 2, "verifier", OriginKeepCIFix, 40, 0.25) // keeper, not verifier
	goalStatsAttempt(t, s, a, 3, "resolver", OriginKeepResolve, 8, 0.125)
	goalStatsAttempt(t, s, a, 4, "resolver", OriginResolve, 16, 1)
	goalStatsAttempt(t, s, a, 5, RoleImplementer, OriginRun, 30, 0.5)

	rows, _ := goalStatsRead(t, s)
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want one", rows)
	}
	want := GoalStat{
		Goal:              "g1",
		ImplementerTokens: 40, ImplementerUSD: 1.5,
		VerifierTokens: 100, VerifierUSD: 0.5,
		KeeperTokens: 84, KeeperUSD: 3.375,
		TotalTokens: 224, TotalUSD: 5.375,
		KeeperShare: 3.375 / 5.375,
	}
	if rows[0] != want {
		t.Fatalf("row = %+v\nwant %+v", rows[0], want)
	}
}

func TestGoalStatsSumsAllTokenKindsOfAReusedAttemptOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a")
	id, err := s.StartAttempt(ctx, a, 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAttemptUsage(ctx, id, budget.Usage{InputTokens: 1, OutputTokens: 2, CostUSD: 1}, false); err != nil {
		t.Fatal(err)
	}
	// The run never finished, so a restart reuses the row and keeps its usage as prior usage.
	if id, err = s.StartAttempt(ctx, a, 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
	u := budget.Usage{InputTokens: 10, OutputTokens: 20, CacheWriteTokens: 30, CacheReadTokens: 40, CostUSD: 0.5}
	if err := s.FinishAttempt(ctx, id, "ok", u, false, "", ""); err != nil {
		t.Fatal(err)
	}
	rows, _ := goalStatsRead(t, s)
	if len(rows) != 1 || rows[0].ImplementerTokens != 103 || rows[0].ImplementerUSD != 1.5 {
		t.Fatalf("rows = %+v, want implementer 103 tokens and $1.5", rows)
	}
}

func TestGoalStatsKeeperShareIsZeroWithoutCost(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a")
	goalStatsAttempt(t, s, a, 1, RoleImplementer, OriginRun, 0, 0)
	goalStatsAttempt(t, s, a, 2, RoleImplementer, OriginKeepFix, 5, 0)
	rows, total := goalStatsRead(t, s)
	if len(rows) != 1 || rows[0].KeeperShare != 0 || rows[0].TotalUSD != 0 || rows[0].KeeperTokens != 5 {
		t.Fatalf("rows = %+v, want keeper_share 0 at zero cost", rows)
	}
	if total.KeeperShare != 0 {
		t.Fatalf("total keeper_share = %v, want 0", total.KeeperShare)
	}
}

func TestGoalStatsCountsRestacksCombinedChecksAndCIFixesPerGoal(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a") // g1/a
	b := goalStatsGoalTask(t, s, "b") // g2/b
	goalStatsAttempt(t, s, a, 1, RoleImplementer, OriginRun, 10, 1)
	goalStatsAttempt(t, s, b, 1, RoleImplementer, OriginRun, 10, 1)

	goalStatsEvent(t, s, "task-restacked", "g1", a, nil)
	goalStatsEvent(t, s, "task-restacked", "g1", a, nil)
	goalStatsEvent(t, s, "task-restacked", "g2", b, nil)
	goalStatsEvent(t, s, "ci-fix-started", "g2", b, map[string]any{"seq": 1})
	// One check naming both goals counts once for each; branches are named by task id or by
	// branch name; a check naming the same goal twice counts once; an unknown branch is ignored.
	goalStatsEvent(t, s, "combined-checked", "", "", map[string]any{"branches": []string{a, b}})
	goalStatsEvent(t, s, "combined-checked", "", "", map[string]any{"branches": []string{"mill/" + a, a}})
	goalStatsEvent(t, s, "combined-checked", "", "", map[string]any{"branches": []string{"g9/x"}})
	goalStatsEvent(t, s, "combined-checked", "", "", map[string]any{"branches": []string{}})

	rows, _ := goalStatsRead(t, s)
	if len(rows) != 2 || rows[0].Goal != "g1" || rows[1].Goal != "g2" {
		t.Fatalf("rows = %+v, want g1 and g2", rows)
	}
	if r := rows[0]; r.Restacks != 2 || r.CombinedChecks != 2 || r.CIFixes != 0 {
		t.Fatalf("g1 = %+v, want 2 restacks, 2 combined checks, 0 CI fixes", r)
	}
	if r := rows[1]; r.Restacks != 1 || r.CombinedChecks != 1 || r.CIFixes != 1 {
		t.Fatalf("g2 = %+v, want 1 restack, 1 combined check, 1 CI fix", r)
	}
}

func TestGoalStatsTotalRowSumsAllGoals(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a")
	b := goalStatsGoalTask(t, s, "b")
	goalStatsGoalTask(t, s, "c") // no attempts: no row
	goalStatsAttempt(t, s, a, 1, RoleImplementer, OriginRun, 10, 1)
	goalStatsAttempt(t, s, a, 1, "verifier", OriginRun, 4, 0.5)
	goalStatsAttempt(t, s, b, 1, RoleImplementer, OriginRun, 20, 2)
	goalStatsAttempt(t, s, b, 2, RoleImplementer, OriginKeepCIFix, 6, 0.5)
	goalStatsEvent(t, s, "task-restacked", "g1", a, nil)
	goalStatsEvent(t, s, "ci-fix-started", "g2", b, nil)
	goalStatsEvent(t, s, "combined-checked", "", "", map[string]any{"branches": []string{a, b}})

	rows, total := goalStatsRead(t, s)
	if len(rows) != 2 {
		t.Fatalf("rows = %+v, want g1 and g2 only", rows)
	}
	want := GoalStat{
		Goal:              "total",
		ImplementerTokens: 30, ImplementerUSD: 3,
		VerifierTokens: 4, VerifierUSD: 0.5,
		KeeperTokens: 6, KeeperUSD: 0.5,
		TotalTokens: 40, TotalUSD: 4,
		KeeperShare: 0.125,
		Restacks:    1, CombinedChecks: 2, CIFixes: 1,
	}
	if total != want {
		t.Fatalf("total = %+v\nwant %+v", total, want)
	}
}

func TestGoalStatsOrdersGoalsByNumericID(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	var ids []string
	for i := 0; i < 10; i++ {
		ids = append(ids, goalStatsGoalTask(t, s, "t"))
	}
	goalStatsAttempt(t, s, ids[9], 1, RoleImplementer, OriginRun, 1, 1) // g10
	goalStatsAttempt(t, s, ids[1], 1, RoleImplementer, OriginRun, 1, 1) // g2
	rows, _ := goalStatsRead(t, s)
	if len(rows) != 2 || rows[0].Goal != "g2" || rows[1].Goal != "g10" {
		t.Fatalf("rows = %+v, want g2 then g10", rows)
	}
}

func TestGoalStatsTotalsUseSortedGoalOrder(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ids := []string{
		goalStatsGoalTask(t, s, "a"),
		goalStatsGoalTask(t, s, "b"),
		goalStatsGoalTask(t, s, "c"),
	}
	// This sorted order sums to 1; a different order can round away the final 1.
	for i, usd := range []float64{1e16, -1e16, 1} {
		goalStatsAttempt(t, s, ids[i], 1, RoleImplementer, OriginRun, 0, usd)
	}

	var expected float64
	for _, usd := range []float64{1e16, -1e16, 1} {
		expected += usd
	}

	var first uint64
	for call := 0; call < 10; call++ {
		rows, total := goalStatsRead(t, s)
		if len(rows) != len(ids) {
			t.Fatalf("rows = %+v, want %d goals", rows, len(ids))
		}
		var inOrder float64
		for i, row := range rows {
			if row.Goal != "g"+strconv.Itoa(i+1) {
				t.Fatalf("rows[%d].Goal = %q, want g%d", i, row.Goal, i+1)
			}
			inOrder += row.ImplementerUSD
		}
		bits := math.Float64bits(total.ImplementerUSD)
		if bits != math.Float64bits(inOrder) {
			t.Fatalf("call %d total implementer USD = %.17g, want sorted-row sum %.17g", call, total.ImplementerUSD, inOrder)
		}
		if call == 0 {
			first = bits
		} else if bits != first {
			t.Fatalf("call %d total implementer USD bits = %x, first call = %x", call, bits, first)
		}
		if bits != math.Float64bits(expected) {
			t.Fatalf("total implementer USD = %.17g, want in-order sum %.17g", total.ImplementerUSD, expected)
		}
	}
}

func TestGoalStatsFailsOnCorruptCombinedCheckedEvent(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	a := goalStatsGoalTask(t, s, "a")
	goalStatsAttempt(t, s, a, 1, RoleImplementer, OriginRun, 10, 1)
	res, err := s.DB().Exec(`INSERT INTO events (at, kind, data) VALUES ('2026-01-01T00:00:00Z', 'combined-checked', 'not json')`)
	if err != nil {
		t.Fatal(err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	rows, _, err := s.GoalStats(context.Background())
	if err == nil {
		t.Fatalf("GoalStats = %+v, want an error for the corrupt event", rows)
	}
	for _, want := range []string{"event " + strconv.FormatInt(seq, 10), "check the mill database"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err, want)
		}
	}
}
