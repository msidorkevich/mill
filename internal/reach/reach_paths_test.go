package reach

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

func TestReachPathsDocsOnlyRunsNoCommand(t *testing.T) {
	dir, _, head := changeRepo(t, "README.md", "docs/guide.txt")
	marker := filepath.Join(t.TempDir(), "ran")
	for _, script := range []string{"", "touch " + marker + "\necho ./...\n"} {
		res, err := ReachPaths(context.Background(), reachCfg(t, script), dir, head, []string{"README.md", "docs/guide.txt"})
		if err != nil {
			t.Fatal(err)
		}
		if !res.DocsOnly || res.Unknown || res.Everything || res.Reaches("internal/cli") {
			t.Fatalf("res = %+v", res)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the reach command ran for docs-only paths")
	}
}

func TestReachPathsWithoutCommandIsUnknown(t *testing.T) {
	dir, _, head := changeRepo(t, "internal/cli/a.go")
	res, err := ReachPaths(context.Background(), reachCfg(t, ""), dir, head, []string{"internal/cli/a.go"})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Unknown || res.DocsOnly || res.Reaches("internal/cli") {
		t.Fatalf("res = %+v", res)
	}
}

func TestReachPathsCommandGetsExactlyTheGivenPaths(t *testing.T) {
	dir, _, head := changeRepo(t, "b.go", "a/c.go", "docs/x.md")
	out := filepath.Join(t.TempDir(), "seen.txt")
	script := "cp \"$MILL_GATE_CHANGED_FILES\" " + testenv.Quote(out) + "\necho ./a\n"
	paths := []string{"a/c.go", "z/only.go"}
	res, err := ReachPaths(context.Background(), reachCfg(t, script), dir, head, paths)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"./a"}; !reflect.DeepEqual(res.Packages, want) {
		t.Fatalf("Packages = %v, want %v", res.Packages, want)
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if want := "a/c.go\nz/only.go\n"; string(got) != want {
		t.Fatalf("changed files = %q, want %q", got, want)
	}
}

func TestReachPathsMixedDocsAndCodeRunsCommand(t *testing.T) {
	dir, _, head := changeRepo(t, "a.go", "README.md")
	res, err := ReachPaths(context.Background(), reachCfg(t, "echo ./a\n"), dir, head, []string{"README.md", "a.go"})
	if err != nil {
		t.Fatal(err)
	}
	if res.DocsOnly || !res.Reaches("a") {
		t.Fatalf("res = %+v", res)
	}
}

func TestOwnPathsCutsGlobsAtFirstWildcard(t *testing.T) {
	got := OwnPaths([]string{"internal/foo/**", "a/*.go", "docs/x.md", "b/?/c", "d/[ab].go"})
	want := []string{"internal/foo/", "a/", "docs/x.md", "b/", "d/"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OwnPaths = %v, want %v", got, want)
	}
}

func TestOwnPathsRemovesDuplicatesKeepingFirstOrder(t *testing.T) {
	got := OwnPaths([]string{"internal/foo/**", "internal/foo/*.go", "a/b.go", "internal/foo/x", "a/b.go"})
	want := []string{"internal/foo/", "a/b.go", "internal/foo/x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("OwnPaths = %v, want %v", got, want)
	}
	if strings.Join(OwnPaths(nil), ",") != "" {
		t.Fatal("OwnPaths(nil) must be empty")
	}
}
