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

// importLegacySetup returns a shared store holding goals g1 and g2 of another repository and
// a repository whose legacy store holds g1 and g2 in status legacyStatus.
func importLegacySetup(t *testing.T, legacyStatus string) (shared, root string) {
	t.Helper()
	ctx := context.Background()
	shared = sharedStorePath(t)
	other := sharedStoreInit(t, shared)
	s := sharedStoreOpen(t, shared, store.Repo{Root: other})
	for _, title := range []string{"a", "b"} {
		if _, err := s.CreateGoal(ctx, title, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	root, _ = sharedStoreLegacyRepo(t)
	l, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.DB().Exec(`UPDATE goals SET status = ?`, legacyStatus); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return shared, root
}

// importLegacyGoals returns "id repo_root" for every goal in the store at path.
func importLegacyGoals(t *testing.T, path string) []string {
	t.Helper()
	s := sharedStoreOpen(t, path, store.Repo{})
	rows, err := s.DB().Query(`SELECT id || ' ' || repo_root FROM goals ORDER BY CAST(substr(id, 2) AS INTEGER)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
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

func TestImportMergesLegacyStoreBacksUpAndRenamesIt(t *testing.T) {
	t.Parallel()
	shared, root := importLegacySetup(t, store.GoalLanded)

	r := runEnv(t, root, Env{StorePath: shared}, "import")
	if r.code != ExitOK {
		t.Fatalf("import: %+v", r)
	}
	for _, want := range []string{"g1 -> g3\n", "g2 -> g4\n", "Backed up the shared store " + shared} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	backups, err := filepath.Glob(filepath.Join(filepath.Dir(shared), "backups", "mill-import-*.db"))
	if err != nil || len(backups) != 1 {
		t.Fatalf("backups = %v, %v; want one mill-import backup", backups, err)
	}
	if got := importLegacyGoals(t, backups[0]); len(got) != 2 {
		t.Errorf("backup goals = %q, want the two goals from before the import", got)
	}
	got := importLegacyGoals(t, shared)
	if len(got) != 4 || got[2] != "g3 "+root || got[3] != "g4 "+root {
		t.Errorf("shared goals = %q, want g3 and g4 recorded for %s", got, root)
	}
	db := project.PathsAt(root).DB
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Errorf("legacy store %s still exists (err %v)", db, err)
	}
	if _, err := os.Stat(db + ".imported"); err != nil {
		t.Errorf("renamed legacy store: %v", err)
	}

	// The notice stops: another command opens the shared store without suggesting import.
	r = runEnv(t, root, Env{StorePath: shared}, "goal", "list")
	if r.code != ExitOK || strings.Contains(r.stderr, "mill import") {
		t.Errorf("goal list after import: %+v", r)
	}
}

func TestImportRefusesInFlightGoalAndLeavesStoresUnchanged(t *testing.T) {
	t.Parallel()
	shared, root := importLegacySetup(t, store.GoalRunning)

	r := runEnv(t, root, Env{StorePath: shared}, "import")
	if r.code != ExitError {
		t.Fatalf("import: %+v, want exit %d", r, ExitError)
	}
	want := "goal g1 is still in flight and g1 is taken in the shared store; land, finish or drop it with the legacy store, then run mill import again"
	if !strings.Contains(r.stderr, want) {
		t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
	}
	if got := importLegacyGoals(t, shared); len(got) != 2 {
		t.Errorf("shared goals = %q, want the two goals from before", got)
	}
	if _, err := os.Stat(project.PathsAt(root).DB); err != nil {
		t.Errorf("legacy store was moved: %v", err)
	}
}

func TestImportWithoutLegacyStoreFails(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root := sharedStoreInit(t, shared)

	r := runEnv(t, root, Env{StorePath: shared}, "import")
	if r.code != ExitError {
		t.Fatalf("import: %+v, want exit %d", r, ExitError)
	}
	if !strings.Contains(r.stderr, "no legacy store to import") || !strings.Contains(r.stderr, project.PathsAt(root).DB) {
		t.Errorf("stderr = %q, want it to name the missing legacy store", r.stderr)
	}
}

func TestImportListedInUsage(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "  import ") {
		t.Errorf("help: %+v", r)
	}
}
