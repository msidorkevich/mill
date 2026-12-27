package overlap

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// repo creates a temporary repository with one commit on main and returns its path.
func repo(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	ctx := testenv.HangContext(t)
	mustRun(t, ctx, dir, "init", "-q", "-b", "main")
	writeFile(t, dir, "README", "hi\n")
	if _, err := gitx.CommitAll(ctx, dir, "initial"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func mustRun(t *testing.T, ctx context.Context, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(ctx, dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeFile(t *testing.T, dir, name, body string) {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// commit writes the files on the current branch in dir and commits them.
func commit(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		writeFile(t, dir, name, body)
	}
	if _, err := gitx.CommitAll(testenv.HangContext(t), dir, "change"); err != nil {
		t.Fatal(err)
	}
}

func TestSharedReturnsFileChangedOnBothSides(t *testing.T) {
	t.Parallel()
	a := []string{"internal/x/a.go", "cmd/main.go"}
	b := []string{"cmd/main.go", "other/b.go"}
	// cmd/main.go is changed on both sides, and cmd is the directory both sides change files in.
	got := Shared(a, b)
	if !reflect.DeepEqual(got, []string{"cmd", "cmd/main.go"}) {
		t.Errorf("Shared = %v, want [cmd cmd/main.go]", got)
	}
}

func TestSharedReturnsDirectoryWhenSidesChangeDifferentFilesInIt(t *testing.T) {
	t.Parallel()
	got := Shared([]string{"internal/pkg/a.go"}, []string{"internal/pkg/b.go"})
	if !reflect.DeepEqual(got, []string{"internal/pkg"}) {
		t.Errorf("Shared = %v, want [internal/pkg]", got)
	}
}

func TestSharedIgnoresDocsPaths(t *testing.T) {
	t.Parallel()
	a := []string{"README.md", "docs/GUIDE.md", "docs/tools/x.go", "notes/plan.md"}
	b := []string{"README.md", "docs/GUIDE.md", "docs/tools/x.go", "notes/plan.md"}
	if got := Shared(a, b); len(got) != 0 {
		t.Errorf("Shared of docs-only changes = %v, want none", got)
	}
	if got := Shared([]string{"docs/REFERENCE.md", "internal/a/a.go"}, []string{"docs/REFERENCE.md"}); len(got) != 0 {
		t.Errorf("Shared with a docs file on both sides = %v, want none", got)
	}
}

func TestSharedEmptySideSharesNothing(t *testing.T) {
	t.Parallel()
	paths := []string{"internal/a/a.go", "cmd/main.go"}
	if got := Shared(nil, paths); len(got) != 0 {
		t.Errorf("Shared(nil, paths) = %v, want none", got)
	}
	if got := Shared(paths, []string{}); len(got) != 0 {
		t.Errorf("Shared(paths, empty) = %v, want none", got)
	}
}

func TestPathsReturnsChangedPathsOfBranchAgainstBase(t *testing.T) {
	t.Parallel()
	ctx := testenv.HangContext(t)
	dir := repo(t)
	mustRun(t, ctx, dir, "checkout", "-q", "-b", "feat")
	commit(t, dir, map[string]string{"internal/a/a.go": "a\n", "docs/X.md": "x\n"})
	got, err := Paths(ctx, dir, "main", "feat")
	if err != nil {
		t.Fatalf("Paths: %v", err)
	}
	if !reflect.DeepEqual(got, []string{"docs/X.md", "internal/a/a.go"}) {
		t.Errorf("Paths = %v, want [docs/X.md internal/a/a.go]", got)
	}
}

func TestPathsNamesCommitsOnGitFailure(t *testing.T) {
	t.Parallel()
	ctx := testenv.HangContext(t)
	dir := repo(t)
	_, err := Paths(ctx, dir, "no-such-base", "main")
	if err == nil {
		t.Fatal("Paths with an unknown base succeeded, want an error")
	}
	for _, want := range []string{"no-such-base", "main"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}
