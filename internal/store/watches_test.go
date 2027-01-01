package store

import (
	"context"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tkwOpen opens a store scoped to repo (unscoped when "") whose liveness check reports the
// pids in dead as dead and every other pid as alive.
func tkwOpen(t *testing.T, repo string, dead map[int]bool) *Store {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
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

func tkwClaimer(pid int) Claimer {
	return Claimer{Owner: "owner-" + strconv.Itoa(pid), PID: pid, Command: "keep", Executable: "mill"}
}

func tkwStart(t *testing.T, s *Store, pid int, root, goal string, at time.Time) int64 {
	t.Helper()
	id, err := s.StartKeeperWatch(context.Background(), tkwClaimer(pid), root, goal, at)
	if err != nil {
		t.Fatalf("StartKeeperWatch(%s, %q): %v", root, goal, err)
	}
	return id
}

func tkwByID(t *testing.T, s *Store) map[int64]KeeperWatch {
	t.Helper()
	ws, err := s.KeeperWatches(context.Background())
	if err != nil {
		t.Fatalf("KeeperWatches: %v", err)
	}
	out := map[int64]KeeperWatch{}
	for _, w := range ws {
		out[w.ID] = w
	}
	return out
}

func TestKeeperWatchMigrationAddsTable(t *testing.T) {
	t.Parallel()
	// Schema 21 had no keeper_watches; migration 22 adds it.
	if LatestVersion < 22 || !strings.Contains(migrations[21].SQL, "CREATE TABLE keeper_watches") {
		t.Fatalf("LatestVersion = %d; want migration 22 to create keeper_watches", LatestVersion)
	}
	s := openMigrated(t, filepath.Join(t.TempDir(), "mill.db"))
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'keeper_watches'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("keeper_watches table count = %d, %v; want 1", n, err)
	}
}

func TestKeeperWatchPassRunningAndEnded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	id := tkwStart(t, s, 10, "/repo", "g1", fixed)

	w := tkwByID(t, s)[id]
	if w.PassRunning || !w.Live || w.RepoRoot != "/repo" || w.GoalID != "g1" || w.PID != 10 ||
		w.Command != "keep" || w.Executable != "mill" || !w.StartedAt.Equal(fixed) {
		t.Fatalf("new watch = %+v", w)
	}

	passAt := fixed.Add(time.Minute)
	if err := s.KeeperPassStarted(ctx, id, passAt); err != nil {
		t.Fatalf("KeeperPassStarted: %v", err)
	}
	if w = tkwByID(t, s)[id]; !w.PassRunning || !w.PassStartedAt.Equal(passAt) {
		t.Fatalf("after pass start: PassRunning = %v, PassStartedAt = %v; want running at %v", w.PassRunning, w.PassStartedAt, passAt)
	}

	endAt := passAt.Add(time.Minute)
	next := endAt.Add(5 * time.Minute)
	if err := s.KeeperPassEnded(ctx, id, endAt, []string{"merged t1", "fixed CI of t2"}, "gh failed", next); err != nil {
		t.Fatalf("KeeperPassEnded: %v", err)
	}
	w = tkwByID(t, s)[id]
	if w.PassRunning || !w.PassEndedAt.Equal(endAt) || !slices.Equal(w.Actions, []string{"merged t1", "fixed CI of t2"}) ||
		w.PassError != "gh failed" || !w.NextPassAt.Equal(next) {
		t.Fatalf("after pass end = %+v", w)
	}

	// A zero next stores none; a new pass runs again.
	if err := s.KeeperPassStarted(ctx, id, endAt.Add(time.Minute)); err != nil {
		t.Fatalf("KeeperPassStarted: %v", err)
	}
	if w = tkwByID(t, s)[id]; !w.PassRunning {
		t.Fatalf("second pass not running: %+v", w)
	}
	if err := s.KeeperPassEnded(ctx, id, endAt.Add(2*time.Minute), nil, "", time.Time{}); err != nil {
		t.Fatalf("KeeperPassEnded: %v", err)
	}
	if w = tkwByID(t, s)[id]; w.PassRunning || !w.NextPassAt.IsZero() || len(w.Actions) != 0 || w.PassError != "" {
		t.Fatalf("after second pass = %+v", w)
	}
}

func TestKeeperWatchLiveFalseWhenStoppedOrDead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", map[int]bool{20: true})
	live := tkwStart(t, s, 10, "/repo", "g1", fixed)
	dead := tkwStart(t, s, 20, "/repo", "g2", fixed)
	stopped := tkwStart(t, s, 30, "/repo", "g3", fixed)
	if err := s.StopKeeperWatch(ctx, stopped, fixed.Add(time.Hour), "interrupted"); err != nil {
		t.Fatalf("StopKeeperWatch: %v", err)
	}
	ws := tkwByID(t, s)
	if !ws[live].Live {
		t.Errorf("watch of a live process: Live = false, want true")
	}
	if ws[dead].Live {
		t.Errorf("watch of a dead process: Live = true, want false")
	}
	if w := ws[stopped]; w.Live || !w.StoppedAt.Equal(fixed.Add(time.Hour)) || w.StopReason != "interrupted" {
		t.Errorf("stopped watch = %+v; want not live, stopped with reason", w)
	}
}

func TestKeeperWatchStartRemovesEndedRowsOfSameGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", map[int]bool{20: true})
	stopped := tkwStart(t, s, 10, "/repo", "g1", fixed)
	if err := s.StopKeeperWatch(ctx, stopped, fixed, "done"); err != nil {
		t.Fatalf("StopKeeperWatch: %v", err)
	}
	dead := tkwStart(t, s, 20, "/repo", "g1", fixed)
	other := tkwStart(t, s, 40, "/repo", "g2", fixed)
	otherRepo := tkwStart(t, s, 20, "/other", "g1", fixed)

	fresh := tkwStart(t, s, 50, "/repo", "g1", fixed.Add(time.Minute))
	ws := tkwByID(t, s)
	if _, ok := ws[stopped]; ok {
		t.Errorf("stopped watch %d of the same goal kept", stopped)
	}
	if _, ok := ws[dead]; ok {
		t.Errorf("dead watch %d of the same goal kept", dead)
	}
	if w, ok := ws[other]; !ok || !w.Live {
		t.Errorf("live watch of another goal = %+v, %v; want kept and live", w, ok)
	}
	if _, ok := ws[otherRepo]; !ok {
		t.Errorf("dead watch of another repository removed")
	}
	if _, ok := ws[fresh]; !ok || len(ws) != 3 {
		t.Errorf("watches = %v; want the new watch, the other goal's and the other repository's", ws)
	}
}

func TestKeeperWatchStartKeepsLiveRowOfSameGoal(t *testing.T) {
	t.Parallel()
	s := tkwOpen(t, "", nil)
	first := tkwStart(t, s, 10, "/repo", "", fixed)
	second := tkwStart(t, s, 11, "/repo", "", fixed)
	ws := tkwByID(t, s)
	if _, ok := ws[first]; !ok || len(ws) != 2 || first == second {
		t.Fatalf("watches = %v; want both live watches", ws)
	}
}

func TestKeeperWatchesScopedToRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	all, err := Open(ctx, path, Options{ClaimAlive: func(TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { all.Close() })
	mine := tkwStart(t, all, 10, "/repo/a", "g1", fixed)
	tkwStart(t, all, 11, "/repo/b", "g2", fixed)

	scoped, err := Open(ctx, path, Options{Repo: Repo{Root: "/repo/a"}, ClaimAlive: func(TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatalf("Open scoped: %v", err)
	}
	t.Cleanup(func() { scoped.Close() })
	ws, err := scoped.KeeperWatches(ctx)
	if err != nil || len(ws) != 1 || ws[0].ID != mine {
		t.Fatalf("scoped KeeperWatches = %+v, %v; want only watch %d", ws, err, mine)
	}
	if ws, err := all.KeeperWatches(ctx); err != nil || len(ws) != 2 {
		t.Fatalf("unscoped KeeperWatches = %+v, %v; want both", ws, err)
	}
}

func TestKeeperWatchUpdateOfMissingIDFails(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	for name, err := range map[string]error{
		"KeeperPassStarted": s.KeeperPassStarted(ctx, 99, fixed),
		"KeeperPassEnded":   s.KeeperPassEnded(ctx, 99, fixed, nil, "", time.Time{}),
		"StopKeeperWatch":   s.StopKeeperWatch(ctx, 99, fixed, "done"),
	} {
		if err == nil || !strings.Contains(err.Error(), "keeper watch 99") {
			t.Errorf("%s of a missing watch = %v; want an error naming watch 99", name, err)
		}
	}
}

func TestKeeperWatchForGoal(t *testing.T) {
	t.Parallel()
	early, late := fixed, fixed.Add(time.Hour)
	goalDead := KeeperWatch{ID: 1, RepoRoot: "/repo", GoalID: "g1", StartedAt: late}
	repoLive := KeeperWatch{ID: 2, RepoRoot: "/repo", GoalID: "", StartedAt: early, Live: true}
	otherRepo := KeeperWatch{ID: 3, RepoRoot: "/other", GoalID: "", StartedAt: late, Live: true}
	otherGoal := KeeperWatch{ID: 4, RepoRoot: "/repo", GoalID: "g2", StartedAt: late, Live: true}

	if w, ok := WatchForGoal([]KeeperWatch{goalDead, otherRepo, otherGoal}, "/repo", "g1"); !ok || w.ID != 1 {
		t.Errorf("goal-specific match = %d, %v; want 1", w.ID, ok)
	}
	if w, ok := WatchForGoal([]KeeperWatch{repoLive, otherRepo, otherGoal}, "/repo", "g1"); !ok || w.ID != 2 {
		t.Errorf("repo-wide match = %d, %v; want 2", w.ID, ok)
	}
	if w, ok := WatchForGoal([]KeeperWatch{goalDead, repoLive}, "/repo", "g1"); !ok || w.ID != 2 {
		t.Errorf("live preferred = %d, %v; want 2", w.ID, ok)
	}
	// Among watches equally live, the latest pass or start wins.
	passed := KeeperWatch{ID: 5, RepoRoot: "/repo", GoalID: "", StartedAt: early, PassEndedAt: late.Add(time.Minute)}
	if w, ok := WatchForGoal([]KeeperWatch{goalDead, passed}, "/repo", "g1"); !ok || w.ID != 5 {
		t.Errorf("latest pass = %d, %v; want 5", w.ID, ok)
	}
	if _, ok := WatchForGoal([]KeeperWatch{otherRepo, otherGoal}, "/repo", "g1"); ok {
		t.Errorf("match found among watches of other goals and repositories")
	}
}
