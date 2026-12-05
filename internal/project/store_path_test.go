package project

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestStorePathUsesMillDB(t *testing.T) {
	root := t.TempDir()
	abs := filepath.Join(t.TempDir(), "x.db")
	got, err := StorePath(envOf(map[string]string{"MILL_DB": abs, "XDG_DATA_HOME": "/xdg"}), "/h", root)
	if err != nil || got != abs {
		t.Fatalf("absolute MILL_DB: got %q, %v", got, err)
	}
	got, err = StorePath(envOf(map[string]string{"MILL_DB": "data/y.db"}), "/h", root)
	if err != nil || got != filepath.Join(root, "data", "y.db") {
		t.Fatalf("relative MILL_DB: got %q, %v", got, err)
	}
}

func TestStorePathFallsBackToXDGThenHome(t *testing.T) {
	xdg := t.TempDir()
	home := t.TempDir()
	got, err := StorePath(envOf(map[string]string{"XDG_DATA_HOME": xdg}), home, "/r")
	if err != nil || got != filepath.Join(xdg, "mill", "mill.db") {
		t.Fatalf("xdg: got %q, %v", got, err)
	}
	want := filepath.Join(home, ".local", "share", "mill", "mill.db")
	for _, env := range []map[string]string{{}, {"XDG_DATA_HOME": "relative/dir"}} {
		got, err = StorePath(envOf(env), home, "/r")
		if err != nil || got != want {
			t.Fatalf("home fallback with %v: got %q, %v", env, got, err)
		}
	}
}

func TestStorePathWithoutHomeSaysToSetMillDB(t *testing.T) {
	t.Setenv("HOME", "")
	_, err := StorePath(envOf(nil), "", "/r")
	if err == nil {
		t.Skip("home directory resolvable on this platform")
	}
	if !contains(err.Error(), "MILL_DB") {
		t.Fatalf("error should mention MILL_DB: %v", err)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestRepoIdentityReportsRootAndRemote(t *testing.T) {
	root := gitInit(t)
	ctx := context.Background()
	got, err := RepoIdentity(ctx, root, "origin")
	if err != nil || got.Root != root || got.Remote != "" {
		t.Fatalf("missing remote: got %+v, %v", got, err)
	}
	if out, err := exec.Command(gitx.Bin(), "-C", root, "remote", "add", "origin", "https://example.com/a/b.git").CombinedOutput(); err != nil {
		t.Fatalf("remote add: %v: %s", err, out)
	}
	sub := filepath.Join(root, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = RepoIdentity(ctx, sub, "origin")
	if err != nil || got.Root != root || got.Remote != "https://example.com/a/b.git" {
		t.Fatalf("with remote: got %+v, %v", got, err)
	}
}

func TestRepoIdentityOutsideRepositoryFails(t *testing.T) {
	if _, err := RepoIdentity(context.Background(), t.TempDir(), "origin"); err == nil {
		t.Fatal("expected an error outside a git repository")
	}
}

func TestLegacyStoreReportsOnlyADistinctExistingFile(t *testing.T) {
	root := t.TempDir()
	p := PathsAt(root)
	shared := filepath.Join(t.TempDir(), "mill.db")

	if _, ok := LegacyStore(p, shared); ok {
		t.Fatal("missing legacy file must not be reported")
	}
	if err := os.MkdirAll(p.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.DB, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, ok := LegacyStore(p, shared); !ok || got != p.DB {
		t.Fatalf("existing legacy file: got %q, %v", got, ok)
	}
	if _, ok := LegacyStore(p, p.DB); ok {
		t.Fatal("legacy file equal to the shared store must not be reported")
	}
	link := filepath.Join(t.TempDir(), "link.db")
	if err := os.Symlink(p.DB, link); err != nil {
		t.Fatal(err)
	}
	if _, ok := LegacyStore(p, link); ok {
		t.Fatal("symlink to the legacy file is the same file")
	}
}
