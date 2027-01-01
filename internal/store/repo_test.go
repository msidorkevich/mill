package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
)

var (
	repoColA = Repo{Root: "/work/alpha", Remote: "git@example.com:org/alpha.git"}
	repoColB = Repo{Root: "/work/beta"}
)

// repoColOpen opens path scoped to repo (unscoped when repo.Root is empty).
func repoColOpen(t *testing.T, path string, repo Repo) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{Now: func() time.Time { return fixed }, Repo: repo})
	if err != nil {
		t.Fatalf("Open(%s): %v", repo.Root, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// repoColColumns returns the repository columns table has.
func repoColColumns(t *testing.T, s *Store, table string) []string {
	t.Helper()
	rows, err := s.DB().Query(`SELECT name FROM pragma_table_info(?) WHERE name LIKE 'repo_%' ORDER BY name`, table)
	if err != nil {
		t.Fatalf("read %s columns: %v", table, err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func repoColAssertColumns(t *testing.T, s *Store) {
	t.Helper()
	want := []string{"repo_remote", "repo_root"}
	for _, table := range []string{"goals", "tasks"} {
		if got := repoColColumns(t, s, table); !reflect.DeepEqual(got, want) {
			t.Errorf("%s repo columns = %v, want %v", table, got, want)
		}
	}
	for _, idx := range []string{"goals_repo_root", "tasks_repo_root"} {
		var n int
		if err := s.DB().QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, idx).Scan(&n); err != nil || n != 1 {
			t.Errorf("index %s: n = %d, err = %v", idx, n, err)
		}
	}
}

func TestRepoColumnsOnNewDatabase(t *testing.T) {
	t.Parallel()
	// The explicit migrations list keeps Open from starting from the test template.
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"),
		Options{Now: func() time.Time { return fixed }, Repo: repoColA, migrations: migrations[:LatestVersion]})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	repoColAssertColumns(t, s)
}

func TestRepoColumnsMigrationIsAdditiveAndAssignsExistingRows(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	if !migrations[repoColumnsVersion-1].Additive {
		t.Fatalf("migration %d is not additive", repoColumnsVersion)
	}
	path := filepath.Join(t.TempDir(), "mill.db")
	old, err := openWith(ctx, path, migrations[:repoColumnsVersion-1])
	if err != nil {
		t.Fatal(err)
	}
	// Rows written by a mill that predates the repository columns.
	for _, q := range []string{
		`INSERT INTO goals (id, title, status, created_at, updated_at) VALUES ('g1', 'before repos', 'approved', '2026-11-21T12:00:00.000000000Z', '2026-11-21T12:00:00.000000000Z')`,
		`INSERT INTO tasks (id, goal_id, title, kind, spec, status, created_at, updated_at) VALUES ('g1/a', 'g1', 't', 'implement', 's', 'pending', '2026-11-21T12:00:00.000000000Z', '2026-11-21T12:00:00.000000000Z')`,
		`INSERT INTO tasks (id, title, kind, spec, status, created_at, updated_at) VALUES ('single', 't', 'implement', 's', 'pending', '2026-11-21T12:00:00.000000000Z', '2026-11-21T12:00:00.000000000Z')`,
	} {
		if _, err := old.DB().ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	_, minBefore := readMinReader(t, old)
	old.Close()

	s := repoColOpen(t, path, repoColA)
	repoColAssertColumns(t, s)
	if _, minAfter := readMinReader(t, s); minAfter != blockStateMinReaderAfter(minBefore) {
		t.Errorf("min_reader = %d after the repo migration, want %d (unchanged)", minAfter, blockStateMinReaderAfter(minBefore))
	}
	got, err := s.GetGoal(ctx, "g1")
	if err != nil || got.Repo != repoColA {
		t.Fatalf("GetGoal = %+v, %v; want repo %v", got.Repo, err, repoColA)
	}
	for _, id := range []string{"single", "g1/a"} {
		task, err := s.GetTask(ctx, id)
		if err != nil || task.Repo != repoColA {
			t.Errorf("GetTask(%s) repo = %+v, %v; want %v", id, task.Repo, err, repoColA)
		}
	}
}

func TestGoalIDsGlobalAcrossRepositories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)

	g1, err := a.CreateGoal(ctx, "alpha one", nil)
	if err != nil {
		t.Fatal(err)
	}
	g2, err := b.CreateGoal(ctx, "beta one", nil)
	if err != nil {
		t.Fatal(err)
	}
	g3, err := a.CreateGoal(ctx, "alpha two", nil)
	if err != nil {
		t.Fatal(err)
	}
	if g1.ID != "g1" || g2.ID != "g2" || g3.ID != "g3" {
		t.Fatalf("ids = %s, %s, %s; want g1, g2, g3", g1.ID, g2.ID, g3.ID)
	}
	if g1.Repo != repoColA || g3.Repo != repoColA || g2.Repo != repoColB {
		t.Fatalf("repos = %+v, %+v, %+v", g1.Repo, g2.Repo, g3.Repo)
	}

	// Goal tasks copy their goal's repository; single tasks take the store's.
	if err := b.ApproveGoal(ctx, g2.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	task, err := b.GetTask(ctx, TaskID(g2.ID, "b"))
	if err != nil || task.Repo != repoColB {
		t.Fatalf("goal task repo = %+v, %v; want %v", task.Repo, err, repoColB)
	}
	added, err := b.AddGoalTask(ctx, g2.ID, spec("d"), "", plan.Toolchain{})
	if err != nil || added.Task.Repo != repoColB {
		t.Fatalf("added goal task repo = %+v, %v; want %v", added.Task.Repo, err, repoColB)
	}
	if err := a.CreateTask(ctx, spec("solo")); err != nil {
		t.Fatal(err)
	}
	solo, err := a.GetTask(ctx, "solo")
	if err != nil || solo.Repo != repoColA {
		t.Fatalf("single task repo = %+v, %v; want %v", solo.Repo, err, repoColA)
	}
}

func TestRepoScopedListGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)
	all := repoColOpen(t, path, Repo{})
	for _, c := range []struct {
		s     *Store
		title string
	}{{a, "a1"}, {b, "b1"}, {a, "a2"}} {
		if _, err := c.s.CreateGoal(ctx, c.title, nil); err != nil {
			t.Fatal(err)
		}
	}
	titles := func(s *Store) []string {
		t.Helper()
		goals, err := s.ListGoals(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, g := range goals {
			out = append(out, g.Title)
		}
		return out
	}
	if got := titles(a); !reflect.DeepEqual(got, []string{"a1", "a2"}) {
		t.Errorf("ListGoals in A = %v, want [a1 a2]", got)
	}
	if got := titles(b); !reflect.DeepEqual(got, []string{"b1"}) {
		t.Errorf("ListGoals in B = %v, want [b1]", got)
	}
	if got := titles(all); !reflect.DeepEqual(got, []string{"a1", "b1", "a2"}) {
		t.Errorf("ListGoals unscoped = %v, want [a1 b1 a2]", got)
	}
}

func TestOtherRepoErrorOnGetGoalAndGetTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)
	all := repoColOpen(t, path, Repo{})
	g, err := a.CreateGoal(ctx, "alpha", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	taskID := TaskID(g.ID, "a")

	_, err = b.GetGoal(ctx, g.ID)
	var oe *OtherRepoError
	if !errors.As(err, &oe) || oe.Kind != "goal" || oe.ID != g.ID || oe.Root != repoColA.Root || oe.Remote != repoColA.Remote {
		t.Fatalf("GetGoal from B: err = %v (%+v), want OtherRepoError for %s in %s", err, oe, g.ID, repoColA.Root)
	}
	want := "goal g1 belongs to repository /work/alpha (git@example.com:org/alpha.git); run this command in that repository"
	if err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}

	_, err = b.GetTask(ctx, taskID)
	oe = nil
	if !errors.As(err, &oe) || oe.Kind != "task" || oe.ID != taskID || oe.Root != repoColA.Root {
		t.Fatalf("GetTask from B: err = %v, want OtherRepoError for %s in %s", err, taskID, repoColA.Root)
	}
	if !strings.Contains(err.Error(), "task "+taskID+" belongs to repository /work/alpha") {
		t.Errorf("message = %q", err.Error())
	}

	if _, err := a.GetGoal(ctx, g.ID); err != nil {
		t.Errorf("GetGoal from A: %v", err)
	}
	if _, err := all.GetTask(ctx, taskID); err != nil {
		t.Errorf("GetTask unscoped: %v", err)
	}
}

func TestOtherRepoErrorWithoutRemoteOmitsIt(t *testing.T) {
	t.Parallel()
	err := &OtherRepoError{Kind: "goal", ID: "g5", Root: "/work/beta"}
	want := "goal g5 belongs to repository /work/beta; run this command in that repository"
	if err.Error() != want {
		t.Fatalf("message = %q, want %q", err.Error(), want)
	}
}

func TestAssignRepoFillsOnlyRowsWithoutRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	all := repoColOpen(t, path, Repo{})
	b := repoColOpen(t, path, repoColB)

	orphan, err := all.CreateGoal(ctx, "no repo", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := all.CreateTask(ctx, spec("loose")); err != nil {
		t.Fatal(err)
	}
	owned, err := b.CreateGoal(ctx, "beta", nil)
	if err != nil {
		t.Fatal(err)
	}

	n, err := all.AssignRepo(ctx, repoColA)
	if err != nil || n != 2 {
		t.Fatalf("AssignRepo = %d, %v; want 2", n, err)
	}
	if g, err := all.GetGoal(ctx, orphan.ID); err != nil || g.Repo != repoColA {
		t.Errorf("orphan goal repo = %+v, %v; want %v", g.Repo, err, repoColA)
	}
	if task, err := all.GetTask(ctx, "loose"); err != nil || task.Repo != repoColA {
		t.Errorf("loose task repo = %+v, %v; want %v", task.Repo, err, repoColA)
	}
	if g, err := all.GetGoal(ctx, owned.ID); err != nil || g.Repo != repoColB {
		t.Errorf("owned goal repo = %+v, %v; want %v (unchanged)", g.Repo, err, repoColB)
	}
	if n, err := all.AssignRepo(ctx, repoColB); err != nil || n != 0 {
		t.Errorf("second AssignRepo = %d, %v; want 0", n, err)
	}
	if _, err := all.AssignRepo(ctx, Repo{}); err == nil {
		t.Error("AssignRepo with an empty root succeeded, want an error")
	}
}

func TestReposListsEachRepositoryOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)
	all := repoColOpen(t, path, Repo{})

	if got, err := all.Repos(ctx); err != nil || len(got) != 0 {
		t.Fatalf("Repos on empty store = %v, %v; want none", got, err)
	}
	ga, err := a.CreateGoal(ctx, "a1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ApproveGoal(ctx, ga.ID, goalPlan()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateGoal(ctx, "a2", nil); err != nil {
		t.Fatal(err)
	}
	if err := b.CreateTask(ctx, spec("beta-only")); err != nil {
		t.Fatal(err)
	}
	if _, err := all.CreateGoal(ctx, "no repo", nil); err != nil {
		t.Fatal(err)
	}

	got, err := all.Repos(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := []Repo{repoColA, repoColB}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Repos = %+v, want %+v", got, want)
	}
}
