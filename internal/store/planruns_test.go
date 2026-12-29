package store

import (
	"context"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tprOpen opens a temporary store scoped to repo ("" for none) whose claim liveness check
// reports the pids in dead as dead and every other pid as alive.
func tprOpen(t *testing.T, path, repo string, dead map[int]bool) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{
		Now:        func() time.Time { return fixed },
		ClaimAlive: func(c TaskClaim) (bool, error) { return !dead[c.PID], nil },
		Repo:       Repo{Root: repo},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tprStart(t *testing.T, s *Store, pid int, root, text string) int64 {
	t.Helper()
	c := Claimer{Owner: "owner-" + strconv.Itoa(pid), PID: pid, Command: "plan", Executable: "mill"}
	id, err := s.StartPlanRun(context.Background(), c, root, text, fixed)
	if err != nil {
		t.Fatalf("StartPlanRun(%s): %v", root, err)
	}
	return id
}

func tprRuns(t *testing.T, s *Store) map[int64]PlanRun {
	t.Helper()
	rs, err := s.PlanRuns(context.Background())
	if err != nil {
		t.Fatalf("PlanRuns: %v", err)
	}
	out := map[int64]PlanRun{}
	for _, r := range rs {
		out[r.ID] = r
	}
	return out
}

func TestPlanRunIsListedLiveWhileItsProcessLives(t *testing.T) {
	t.Parallel()
	s := tprOpen(t, filepath.Join(t.TempDir(), "mill.db"), "", nil)
	id := tprStart(t, s, 10, "/repo", "add a login page")
	rs := tprRuns(t, s)
	r, ok := rs[id]
	if !ok || len(rs) != 1 {
		t.Fatalf("plan runs = %+v, want run %d", rs, id)
	}
	if !r.Live {
		t.Errorf("Live = false, want true")
	}
	if r.RepoRoot != "/repo" || r.GoalText != "add a login page" || r.PID != 10 || r.Command != "plan" || !r.StartedAt.Equal(fixed) {
		t.Errorf("plan run = %+v, want root /repo, text, pid 10, command plan, started %v", r, fixed)
	}
}

func TestPlanRunIsNotListedAfterItEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tprOpen(t, filepath.Join(t.TempDir(), "mill.db"), "", nil)
	created := tprStart(t, s, 10, "/repo", "one")
	none := tprStart(t, s, 11, "/repo", "two")
	if err := s.EndPlanRun(ctx, created, fixed.Add(time.Minute), "g1"); err != nil {
		t.Fatal(err)
	}
	if err := s.EndPlanRun(ctx, none, fixed.Add(time.Minute), ""); err != nil {
		t.Fatal(err)
	}
	if rs := tprRuns(t, s); len(rs) != 0 {
		t.Errorf("plan runs = %+v, want none", rs)
	}
	var goal string
	if err := s.db.QueryRowContext(ctx, `SELECT goal_id FROM plan_runs WHERE id = ?`, created).Scan(&goal); err != nil {
		t.Fatal(err)
	}
	if goal != "g1" {
		t.Errorf("goal_id = %q, want g1", goal)
	}
}

func TestPlanRunOfADeadProcessIsNotLiveAndRemovedByTheNextStart(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tprOpen(t, filepath.Join(t.TempDir(), "mill.db"), "", map[int]bool{20: true})
	live := tprStart(t, s, 21, "/repo", "live")
	ended := tprStart(t, s, 22, "/repo", "ended")
	dead := tprStart(t, s, 20, "/repo", "dead")
	if err := s.EndPlanRun(ctx, ended, fixed, ""); err != nil {
		t.Fatal(err)
	}
	other := tprStart(t, s, 20, "/other", "dead elsewhere")
	rs := tprRuns(t, s)
	if r, ok := rs[dead]; !ok || r.Live {
		t.Fatalf("dead run: %+v (listed %v), want listed with Live false", r, ok)
	}
	if !rs[live].Live {
		t.Errorf("live run: Live = false, want true")
	}

	next := tprStart(t, s, 23, "/repo", "next")
	var ids []int64
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM plan_runs ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	want := []int64{live, other, next}
	if len(ids) != len(want) {
		t.Fatalf("plan_runs ids = %v, want %v (dead %d and ended %d of /repo removed)", ids, want, dead, ended)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("plan_runs ids = %v, want %v (dead %d and ended %d of /repo removed)", ids, want, dead, ended)
		}
	}
}

func TestPlanRunsOfAScopedStoreListOnlyItsRepository(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "mill.db")
	all := tprOpen(t, path, "", nil)
	mine := tprStart(t, all, 10, "/repo", "mine")
	tprStart(t, all, 11, "/other", "theirs")
	scoped := tprOpen(t, path, "/repo", nil)
	rs := tprRuns(t, scoped)
	if _, ok := rs[mine]; !ok || len(rs) != 1 {
		t.Errorf("scoped plan runs = %+v, want only run %d", rs, mine)
	}
	if n := len(tprRuns(t, all)); n != 2 {
		t.Errorf("unscoped plan runs = %d, want 2", n)
	}
}

func TestPlanRunEndOfAnUnknownIDNamesIt(t *testing.T) {
	t.Parallel()
	s := tprOpen(t, filepath.Join(t.TempDir(), "mill.db"), "", nil)
	err := s.EndPlanRun(context.Background(), 4242, fixed, "")
	if err == nil || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("EndPlanRun(4242) = %v, want an error naming 4242", err)
	}
}

func TestPlanRunStartWithoutARootFails(t *testing.T) {
	t.Parallel()
	s := tprOpen(t, filepath.Join(t.TempDir(), "mill.db"), "", nil)
	if _, err := s.StartPlanRun(context.Background(), NewClaimer("plan"), "", "x", fixed); err == nil {
		t.Fatal("StartPlanRun with an empty root succeeded, want an error")
	}
}
