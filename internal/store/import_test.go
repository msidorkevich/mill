package store

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	importLegacyRepo  = Repo{Root: "/work/legacy", Remote: "git@example.com:org/legacy.git"}
	importLegacyClock = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)
)

// importLegacyOpen opens the unscoped legacy store at path with its own clock.
func importLegacyOpen(t *testing.T, path string, opts Options) *Store {
	t.Helper()
	opts.Now = func() time.Time { return importLegacyClock }
	s, err := Open(context.Background(), path, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// importLegacyExec runs statements on s and fails the test on error.
func importLegacyExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.DB().Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// importLegacyStrings returns the single text column query yields on s.
func importLegacyStrings(t *testing.T, s *Store, query string, args ...any) []string {
	t.Helper()
	rows, err := s.DB().Query(query, args...)
	if err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// importLegacyCounts returns the row count of every table an import writes.
func importLegacyCounts(t *testing.T, s *Store) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, table := range []string{"goals", "tasks", "deps", "attempts", "attempt_groups", "branches", "events"} {
		out[table] = importLegacyStrings(t, s, `SELECT CAST(COUNT(*) AS TEXT) FROM `+table)[0]
	}
	return out
}

// importLegacyShared returns a shared store for repoColA holding goals g1 and g2 (g1 with
// tasks a and b and one attempt), and its path.
func importLegacyShared(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "shared.db")
	s := repoColOpen(t, path, repoColA)
	addTaskGoal(t, s, GoalRunning)
	if _, err := s.CreateGoal(context.Background(), "second", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(context.Background(), "g1/a", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	return s, path
}

// importLegacyWithGoals builds a legacy store with g1 (landed: tasks a and b, b depends on a,
// an attempt with a process group, a branch and events), g2 (done) and g3 (draft), and
// returns its path.
func importLegacyWithGoals(t *testing.T) string {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "legacy", "mill.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	l := importLegacyOpen(t, path, Options{})
	addTaskGoal(t, l, GoalLanded)
	id, err := l.StartAttempt(ctx, "g1/a", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	importLegacyExec(t, l, `INSERT INTO attempt_groups (attempt_id, pgid, since_unix) VALUES (?, 4242, 1)`, id)
	if err := l.SaveBranch(ctx, Branch{TaskID: "g1/a", Name: "mill/g1/a", Base: "main", BaseSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.AppendEvent(ctx, "task-note", "g1", "g1/a", map[string]any{"deps": []string{"g1/a"}, "other": "x"}); err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"two", "three"} {
		if _, err := l.CreateGoal(ctx, title, nil); err != nil {
			t.Fatal(err)
		}
	}
	importLegacyExec(t, l, `UPDATE goals SET status = ? WHERE id = 'g2'`, GoalDone)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestImportLegacyKeepsFreeIDsAndRenumbersTakenOnes(t *testing.T) {
	ctx := context.Background()
	s, _ := importLegacyShared(t)
	legacy := importLegacyWithGoals(t)

	res, err := s.ImportLegacy(ctx, legacy, importLegacyRepo)
	if err != nil {
		t.Fatal(err)
	}
	want := []ImportedGoal{{From: "g1", To: "g4"}, {From: "g2", To: "g5"}, {From: "g3", To: "g3"}}
	if !reflect.DeepEqual(res.Goals, want) {
		t.Fatalf("goals = %+v, want %+v", res.Goals, want)
	}
	if res.Tasks != 2 {
		t.Errorf("tasks = %d, want 2", res.Tasks)
	}

	check := func(name, query string, want ...string) {
		t.Helper()
		if got := importLegacyStrings(t, s, query); !reflect.DeepEqual(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	check("goals", `SELECT id || ' ' || status || ' ' || repo_root FROM goals ORDER BY id`,
		"g1 running /work/alpha", "g2 draft /work/alpha", "g3 draft /work/legacy", "g4 landed /work/legacy", "g5 done /work/legacy")
	check("tasks", `SELECT id || ' ' || goal_id || ' ' || repo_root || ' ' || repo_remote FROM tasks WHERE goal_id = 'g4' ORDER BY id`,
		"g4/a g4 /work/legacy git@example.com:org/legacy.git", "g4/b g4 /work/legacy git@example.com:org/legacy.git")
	check("deps", `SELECT task_id || '>' || depends_on FROM deps WHERE task_id LIKE 'g4/%'`, "g4/b>g4/a")
	check("shared deps", `SELECT task_id || '>' || depends_on FROM deps WHERE task_id LIKE 'g1/%'`, "g1/b>g1/a")
	check("attempts", `SELECT task_id || ' ' || n FROM attempts ORDER BY id`, "g1/a 1", "g4/a 1")
	check("attempt groups", `SELECT a.task_id || ' ' || g.pgid FROM attempt_groups g JOIN attempts a ON a.id = g.attempt_id`, "g4/a 4242")
	check("branches", `SELECT task_id || ' ' || name FROM branches`, "g4/a mill/g1/a")
	check("events", `SELECT goal_id || ' ' || task_id || ' ' || data FROM events WHERE kind = 'task-note'`,
		`g4 g4/a {"deps":["g4/a"],"other":"x"}`)
	check("legacy goal events", `SELECT DISTINCT goal_id FROM events WHERE kind = 'goal-created' ORDER BY goal_id`,
		"g1", "g2", "g3", "g4", "g5")
	check("shared g1 events", `SELECT kind FROM events WHERE goal_id = 'g1' AND kind = 'goal-created'`, "goal-created")

	// The shared store's own goal rows keep their repository.
	l := importLegacyOpen(t, legacy, Options{})
	if got := importLegacyStrings(t, l, `SELECT id FROM goals ORDER BY id`); !reflect.DeepEqual(got, []string{"g1", "g2", "g3"}) {
		t.Errorf("legacy store changed: goals %q", got)
	}
}

func TestImportLegacyRefusesInFlightGoalUnderTakenID(t *testing.T) {
	ctx := context.Background()
	s, _ := importLegacyShared(t)
	legacy := importLegacyWithGoals(t)
	l := importLegacyOpen(t, legacy, Options{})
	importLegacyExec(t, l, `UPDATE goals SET status = ? WHERE id = 'g1'`, GoalRunning)
	importLegacyExec(t, l, `UPDATE goals SET status = ? WHERE id = 'g2'`, GoalBlocked)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	before := importLegacyCounts(t, s)

	_, err := s.ImportLegacy(ctx, legacy, importLegacyRepo)
	if err == nil {
		t.Fatal("import succeeded with in-flight goals under taken IDs")
	}
	for _, g := range []string{"g1", "g2"} {
		want := "goal " + g + " is still in flight and " + g + " is taken in the shared store; land, finish or drop it with the legacy store, then run mill import again"
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "goal g3 ") {
		t.Errorf("error names the free goal g3: %v", err)
	}
	if after := importLegacyCounts(t, s); !reflect.DeepEqual(after, before) {
		t.Errorf("shared store changed: before %v, after %v", before, after)
	}
}

func TestImportLegacyMigratesAnOlderCopy(t *testing.T) {
	ctx := context.Background()
	s, _ := importLegacyShared(t)
	path := filepath.Join(t.TempDir(), "mill.db")
	old := repoColumnsVersion - 1
	l := importLegacyOpen(t, path, Options{migrations: migrations[:old]})
	importLegacyExec(t, l, `INSERT INTO goals (id, title, status, created_at, updated_at)
		VALUES ('g1', 'old', 'done', '2025-01-01T00:00:00.000000000Z', '2025-01-01T00:00:00.000000000Z')`)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	res, err := s.ImportLegacy(ctx, path, importLegacyRepo)
	if err != nil {
		t.Fatal(err)
	}
	if want := []ImportedGoal{{From: "g1", To: "g3"}}; !reflect.DeepEqual(res.Goals, want) {
		t.Fatalf("goals = %+v, want %+v", res.Goals, want)
	}
	if got := importLegacyStrings(t, s, `SELECT title || ' ' || repo_root FROM goals WHERE id = 'g3'`); !reflect.DeepEqual(got, []string{"old /work/legacy"}) {
		t.Errorf("g3 = %q", got)
	}
	l = importLegacyOpen(t, path, Options{migrations: migrations[:old]})
	if v, err := l.SchemaVersion(ctx); err != nil || v != old {
		t.Errorf("legacy schema version = %d, %v; want %d (unchanged)", v, err, old)
	}
}

func TestImportLegacyRefusesNewerSchema(t *testing.T) {
	s, _ := importLegacyShared(t)
	path := filepath.Join(t.TempDir(), "mill.db")
	l := importLegacyOpen(t, path, Options{})
	importLegacyExec(t, l, `PRAGMA user_version = 999`)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	before := importLegacyCounts(t, s)
	_, err := s.ImportLegacy(context.Background(), path, importLegacyRepo)
	if err == nil || !strings.Contains(err.Error(), "upgrade mill") {
		t.Fatalf("err = %v, want an upgrade hint", err)
	}
	if after := importLegacyCounts(t, s); !reflect.DeepEqual(after, before) {
		t.Errorf("shared store changed: before %v, after %v", before, after)
	}
}

func TestImportLegacySkipsGoalsAlreadyMovedToTheSharedStore(t *testing.T) {
	ctx := context.Background()
	legacy := importLegacyWithGoals(t)
	data, err := os.ReadFile(legacy)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "shared.db")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	s := importLegacyOpen(t, path, Options{Repo: importLegacyRepo})
	before := importLegacyCounts(t, s)

	res, err := s.ImportLegacy(ctx, legacy, importLegacyRepo)
	if err != nil {
		t.Fatal(err)
	}
	want := []ImportedGoal{{From: "g1", To: "g1", Present: true}, {From: "g2", To: "g2", Present: true}, {From: "g3", To: "g3", Present: true}}
	if !reflect.DeepEqual(res.Goals, want) || res.Tasks != 0 || res.Events != 0 {
		t.Fatalf("result = %+v, want goals %+v and nothing copied", res, want)
	}
	if after := importLegacyCounts(t, s); !reflect.DeepEqual(after, before) {
		t.Errorf("shared store changed: before %v, after %v", before, after)
	}
}

func TestImportLegacyRefusesEmptyRepository(t *testing.T) {
	s, _ := importLegacyShared(t)
	legacy := importLegacyWithGoals(t)
	if _, err := s.ImportLegacy(context.Background(), legacy, Repo{}); err == nil || !strings.Contains(err.Error(), "repository root is empty") {
		t.Fatalf("err = %v", err)
	}
}

func TestImportLegacyCopiesFlakyFixesWithTheirRenumberedGoal(t *testing.T) {
	ctx := context.Background()
	s, path := importLegacyShared(t)
	legacy := importLegacyWithGoals(t)
	l := importLegacyOpen(t, legacy, Options{})
	importLegacyExec(t, l, `INSERT INTO flaky_fixes (repo_root, name, kind, goal_id, first_task, created_at)
		VALUES ('', 'TestA', 'test', 'g1', 'g1/a', 'x'), ('', 'TestB', 'test', 'g3', 'g1/a', 'x'), ('', 'TestC', 'test', 'g9', 'g1/a', 'x')`)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ImportLegacy(ctx, legacy, importLegacyRepo); err != nil {
		t.Fatal(err)
	}
	got := importLegacyStrings(t, s, `SELECT name || ' ' || goal_id || ' ' || first_task || ' ' || repo_root FROM flaky_fixes ORDER BY name`)
	want := []string{"TestA g4 g4/a /work/legacy", "TestB g3 g4/a /work/legacy"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("flaky_fixes = %q, want %q", got, want)
	}
	// The imported draft goal still covers its test.
	b := flakyGoalTest("TestB")
	if goals, _ := flakyGoalPropose(t, repoColOpen(t, path, importLegacyRepo), nil, b); goals[b] != "g3" {
		t.Errorf("goals = %v, want TestB in g3", goals)
	}
}
