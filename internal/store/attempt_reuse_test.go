package store

import (
	"context"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// reuseStore opens a store whose clock reads *now, with task t1 that has a finished
// implementer attempt 1 (model sonnet, cost 1) so the task shows in the stats.
func reuseStore(t *testing.T, now *time.Time) *Store {
	t.Helper()
	ctx := context.Background()
	s, err := Open(ctx, filepath.Join(t.TempDir(), "mill.db"), Options{Now: func() time.Time { return *now }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	sp := spec("t1")
	sp.Size, sp.Complexity = "S", "low"
	if err := s.CreateTask(ctx, sp); err != nil {
		t.Fatal(err)
	}
	impl, err := s.StartAttempt(ctx, "t1", 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptModel(ctx, impl, "sonnet", "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, impl, "ok", budget.Usage{InputTokens: 1, CostUSD: 1}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// attemptRow returns the task t1's attempt with id.
func attemptRow(t *testing.T, s *Store, id int64) (Attempt, int) {
	t.Helper()
	list, err := s.Attempts(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		if a.ID == id {
			return a, len(list)
		}
	}
	t.Fatalf("attempt %d not found in %+v", id, list)
	return Attempt{}, 0
}

func TestStartAttemptReusesUnfinishedRowAndKeepsItsSpend(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"rate_limited", "auth", AttemptRunning} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			now := fixed
			s := reuseStore(t, &now)

			first, err := s.StartAttempt(ctx, "t1", 1, "verifier")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.SetAttemptProcess(ctx, first, 4242, "claude", "raw.log"); err != nil {
				t.Fatal(err)
			}
			earlier := budget.Usage{InputTokens: 100, OutputTokens: 20, CacheWriteTokens: 5, CacheReadTokens: 7, CostUSD: 0.5}
			if status == AttemptRunning {
				if err := s.UpdateAttemptUsage(ctx, first, earlier, true); err != nil {
					t.Fatal(err)
				}
			} else if err := s.FinishAttempt(ctx, first, status, earlier, true, "out.json", "raw.log", 3*time.Second); err != nil {
				t.Fatal(err)
			}

			now = fixed.Add(time.Hour)
			again, err := s.StartAttempt(ctx, "t1", 1, "verifier")
			if err != nil {
				t.Fatalf("StartAttempt on %s row: %v", status, err)
			}
			if again != first {
				t.Fatalf("StartAttempt returned %d, want the existing row %d", again, first)
			}
			a, rows := attemptRow(t, s, first)
			if rows != 2 {
				t.Fatalf("rows = %d, want 2 (implementer and one verifier)", rows)
			}
			if a.Status != AttemptRunning || !a.StartedAt.Equal(now) || a.EndedAt != nil || a.AgentMS != nil ||
				a.PID != 0 || a.Command != "" || a.OutputPath != "" || a.LogPath != "" {
				t.Fatalf("reused row = %+v; want running since %v with no end, pid, command or paths", a, now)
			}
			if a.Usage != earlier {
				t.Fatalf("reused row usage = %+v, want the earlier run's %+v kept until the new run reports", a.Usage, earlier)
			}

			evs := eventsOfKind(t, s, "t1", "attempt-run-abandoned")
			if len(evs) != 1 {
				t.Fatalf("attempt-run-abandoned events = %v, want one", evs)
			}
			ev := evs[0]
			u, _ := ev["usage"].(map[string]any)
			if ev["attempt"] != float64(1) || ev["role"] != "verifier" || ev["status"] != status || ev["cost_estimated"] != true ||
				u["input_tokens"] != float64(100) || u["output_tokens"] != float64(20) || u["cache_write_tokens"] != float64(5) ||
				u["cache_read_tokens"] != float64(7) || u["cost_usd"] != 0.5 {
				t.Fatalf("event data = %v", ev)
			}

			// A usage update of the new run adds to the earlier run's usage.
			if err := s.UpdateAttemptUsage(ctx, first, budget.Usage{InputTokens: 1, CostUSD: 0.01}, false); err != nil {
				t.Fatal(err)
			}
			if a, _ := attemptRow(t, s, first); a.Usage.InputTokens != 101 || !near(a.Usage.CostUSD, 0.51) {
				t.Fatalf("usage after update = %+v, want earlier + update", a.Usage)
			}

			later := budget.Usage{InputTokens: 40, OutputTokens: 4, CacheWriteTokens: 2, CacheReadTokens: 3, CostUSD: 0.25}
			if err := s.FinishAttempt(ctx, first, "ok", later, false, "out2.json", "raw2.log"); err != nil {
				t.Fatal(err)
			}
			a, rows = attemptRow(t, s, first)
			want := earlier.Add(later)
			if rows != 2 || a.Status != "ok" || a.Usage.InputTokens != want.InputTokens || a.Usage.OutputTokens != want.OutputTokens ||
				a.Usage.CacheWriteTokens != want.CacheWriteTokens || a.Usage.CacheReadTokens != want.CacheReadTokens ||
				!near(a.Usage.CostUSD, want.CostUSD) || !a.CostEstimated {
				t.Fatalf("finished row = %+v (rows %d); want ok with usage %+v, cost estimated", a, rows, want)
			}

			total, err := s.TaskUsage(ctx, "t1")
			if err != nil {
				t.Fatal(err)
			}
			if total.InputTokens != 1+want.InputTokens || total.OutputTokens != want.OutputTokens ||
				total.CacheReadTokens != want.CacheReadTokens || !near(total.CostUSD, 1+want.CostUSD) {
				t.Fatalf("TaskUsage = %+v, want implementer (1 token, $1) + earlier + new %+v", total, want)
			}
			if err := s.SetTaskStatus(ctx, "t1", TaskLanded, "", ""); err != nil {
				t.Fatal(err)
			}
			costs, err := s.GroupTaskCosts(ctx, "S", "low", "sonnet")
			if err != nil || len(costs) != 1 || !near(costs[0], 1.75) {
				t.Fatalf("GroupTaskCosts = %v, %v; want [1.75]", costs, err)
			}
			stats, err := s.ModelStats(ctx)
			if err != nil || len(stats) != 1 || !near(stats[0].AvgCostUSD, 1.75) {
				t.Fatalf("ModelStats = %+v, %v; want avg cost 1.75", stats, err)
			}
		})
	}
}

func TestRecoveredReusedAttemptKeepsEarlierRunsUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	now := fixed
	s := reuseStore(t, &now)
	id, err := s.StartAttempt(ctx, "t1", 1, "verifier")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "transient", budget.Usage{InputTokens: 10, CostUSD: 0.5}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "t1", 1, "verifier"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecoverInterrupted(ctx, map[int64]AbandonedUsage{id: {Usage: budget.Usage{InputTokens: 5, CostUSD: 0.25}}}); err != nil {
		t.Fatal(err)
	}
	a, _ := attemptRow(t, s, id)
	if a.Status != AttemptAbandoned || a.Usage.InputTokens != 15 || !near(a.Usage.CostUSD, 0.75) {
		t.Fatalf("recovered row = %+v; want abandoned with earlier + recovered usage", a)
	}
}

func TestStartAttemptRefusesFinishedRow(t *testing.T) {
	t.Parallel()
	for _, status := range []string{"ok", "fail", "budget_exceeded"} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			now := fixed
			s := reuseStore(t, &now)
			id, err := s.StartAttempt(ctx, "t1", 1, "verifier")
			if err != nil {
				t.Fatal(err)
			}
			if err := s.FinishAttempt(ctx, id, status, budget.Usage{InputTokens: 9, CostUSD: 0.3}, false, "out.json", "raw.log"); err != nil {
				t.Fatal(err)
			}
			before, _ := attemptRow(t, s, id)

			now = fixed.Add(time.Hour)
			_, err = s.StartAttempt(ctx, "t1", 1, "verifier")
			if err == nil {
				t.Fatalf("StartAttempt on a %s row succeeded", status)
			}
			for _, want := range []string{"t1", "#1", "verifier", "finished with status " + status, "retry the task"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			after, rows := attemptRow(t, s, id)
			if rows != 2 || after.Status != before.Status || !after.StartedAt.Equal(before.StartedAt) ||
				after.EndedAt == nil || !after.EndedAt.Equal(*before.EndedAt) || after.Usage != before.Usage ||
				after.OutputPath != before.OutputPath || after.LogPath != before.LogPath {
				t.Fatalf("row changed: before %+v, after %+v (rows %d)", before, after, rows)
			}
			if evs := eventsOfKind(t, s, "t1", "attempt-run-abandoned"); len(evs) != 0 {
				t.Fatalf("attempt-run-abandoned events = %v, want none", evs)
			}
		})
	}
}
