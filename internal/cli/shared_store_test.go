package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// sharedStorePath returns an absolute path for a shared store in a fresh temp directory that
// does not exist yet.
func sharedStorePath(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "share", "mill", "mill.db")
}

// sharedStoreInit runs mill init in a fresh repository against the shared store at shared.
func sharedStoreInit(t *testing.T, shared string) string {
	t.Helper()
	root := gitRepo(t)
	if r := runEnv(t, root, Env{StorePath: shared}, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	return root
}

// sharedStoreOpen opens the database at path, scoped to repo.
func sharedStoreOpen(t *testing.T, path string, repo store.Repo) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), path, store.Options{Repo: repo})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// sharedStoreLegacyRepo makes an initialized repository whose legacy .mill/mill.db holds two
// goals without a repository, and returns its root and the goal IDs.
func sharedStoreLegacyRepo(t *testing.T) (string, []string) {
	t.Helper()
	root := gitRepo(t)
	// MILL_DB=.mill/mill.db (TestMain) makes init create the per-repository store.
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	p := project.PathsAt(root)
	s, err := store.Open(context.Background(), p.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, title := range []string{"one", "two"} {
		g, err := s.CreateGoal(context.Background(), title, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, g.ID)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	return root, ids
}

func TestSharedStoreInitCreatesSharedStoreAndNoLegacyDB(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root := gitRepo(t)
	r := runEnv(t, root, Env{StorePath: shared}, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	if _, err := os.Stat(shared); err != nil {
		t.Fatalf("shared store not created: %v", err)
	}
	if _, err := os.Stat(project.PathsAt(root).DB); !os.IsNotExist(err) {
		t.Errorf(".mill/mill.db exists after init (err %v)", err)
	}
	if want := "  store        " + shared + " (schema v"; !strings.Contains(r.stdout, want) {
		t.Errorf("init output lacks %q:\n%s", want, r.stdout)
	}
	if strings.Contains(r.stdout, "mill.db      schema") {
		t.Errorf("init still prints the mill.db line:\n%s", r.stdout)
	}
	if r.stderr != "" {
		t.Errorf("init printed on stderr: %q", r.stderr)
	}
}

func TestSharedStoreFirstUseMovesLegacyStore(t *testing.T) {
	t.Parallel()
	root, ids := sharedStoreLegacyRepo(t)
	p := project.PathsAt(root)
	shared := sharedStorePath(t)

	r := runEnv(t, root, Env{StorePath: shared}, "goal", "show", ids[0])
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	lines := strings.Split(strings.TrimRight(r.stderr, "\n"), "\n")
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "Moved "+p.DB+" to the shared store "+shared+" (backup ") {
		t.Fatalf("stderr is not the one move line: %q", r.stderr)
	}
	backup := strings.TrimSuffix(strings.TrimPrefix(lines[0], "Moved "+p.DB+" to the shared store "+shared+" (backup "), ")")
	if filepath.Dir(backup) != filepath.Join(p.MillDir, "backups") || !strings.HasPrefix(filepath.Base(backup), "mill-manual-") {
		t.Errorf("backup %q is not .mill/backups/mill-manual-<ts>.db", backup)
	}
	if _, err := os.Stat(backup); err != nil {
		t.Errorf("backup missing: %v", err)
	}
	if _, err := os.Stat(p.DB); err != nil {
		t.Errorf("legacy store removed: %v", err)
	}

	s := sharedStoreOpen(t, shared, store.Repo{})
	goals, err := s.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != len(ids) {
		t.Fatalf("shared store has %d goals, want %d", len(goals), len(ids))
	}
	for _, g := range goals {
		if g.Repo.Root != root {
			t.Errorf("goal %s has repository %q, want %q", g.ID, g.Repo.Root, root)
		}
	}
}

func TestSharedStoreNoticesRemainingLegacyStore(t *testing.T) {
	t.Parallel()
	root, ids := sharedStoreLegacyRepo(t)
	p := project.PathsAt(root)
	shared := sharedStorePath(t)
	if r := runEnv(t, root, Env{StorePath: shared}, "goal", "show", ids[0]); r.code != ExitOK {
		t.Fatalf("first goal show: %+v", r)
	}

	r := runEnv(t, root, Env{StorePath: shared}, "goal", "show", ids[1])
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	want := "Legacy store " + p.DB + " is not in the shared store " + shared + "; run `mill import` to merge it\n"
	if r.stderr != want {
		t.Errorf("stderr = %q, want %q", r.stderr, want)
	}
}

func TestSharedStoreFailedMoveLeavesNoSharedStore(t *testing.T) {
	t.Parallel()
	root, ids := sharedStoreLegacyRepo(t)
	p := project.PathsAt(root)
	// A file where the backup directory should be makes the backup fail.
	if err := os.WriteFile(filepath.Join(p.MillDir, "backups"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	shared := sharedStorePath(t)
	r := runEnv(t, root, Env{StorePath: shared}, "goal", "show", ids[0])
	if r.code == ExitOK {
		t.Fatalf("goal show succeeded: %+v", r)
	}
	if !strings.Contains(r.stderr, "back up the legacy store "+p.DB) {
		t.Errorf("stderr does not say the backup failed: %q", r.stderr)
	}
	if _, err := os.Stat(shared); !os.IsNotExist(err) {
		t.Errorf("shared store left behind (err %v)", err)
	}
}

func TestSharedStoreRefusesOtherRepositoryGoal(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	rootA := sharedStoreInit(t, shared)
	rootB := sharedStoreInit(t, shared)

	g, err := sharedStoreOpen(t, shared, store.Repo{Root: rootA}).CreateGoal(context.Background(), "in A", nil)
	if err != nil {
		t.Fatal(err)
	}

	if r := runEnv(t, rootA, Env{StorePath: shared}, "goal", "show", g.ID); r.code != ExitOK {
		t.Fatalf("goal show in its repository: %+v", r)
	}
	r := runEnv(t, rootB, Env{StorePath: shared}, "goal", "show", g.ID)
	if r.code == ExitOK {
		t.Fatalf("goal show in another repository succeeded: %+v", r)
	}
	want := (&store.OtherRepoError{Kind: "goal", ID: g.ID, Root: rootA}).Error()
	if !strings.Contains(r.stderr, want) {
		t.Errorf("stderr = %q, want it to contain %q", r.stderr, want)
	}
}
