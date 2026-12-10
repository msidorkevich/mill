package gitx

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestStatusListsModifiedUntrackedAndRenamedButNotIgnored(t *testing.T) {
	t.Parallel()
	dir := repo(t)
	ctx := context.Background()
	write := func(name, body string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(".gitignore", "ignored.txt\n")
	write("old name.txt", "moved\n")
	if _, err := CommitAll(ctx, dir, "add files"); err != nil {
		t.Fatal(err)
	}
	if got, err := Status(ctx, dir); err != nil || len(got) != 0 {
		t.Fatalf("Status of a clean tree = %+v, %v", got, err)
	}

	write("README", "changed\n")
	write("ignored.txt", "never listed\n")
	write("sub/dir/new file.txt", "new\n")
	mustRun(t, ctx, dir, "mv", "old name.txt", "new name.txt")

	got, err := Status(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []StatusEntry{
		{Code: " M", Path: "README"},
		{Code: "R ", Path: "new name.txt", Orig: "old name.txt"},
		{Code: "??", Path: "sub/dir/new file.txt"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Status = %+v, want %+v", got, want)
	}
	if !got[2].Untracked() || got[0].Untracked() {
		t.Fatalf("Untracked() wrong for %+v", got)
	}
}

func TestStatusFailsOutsideARepository(t *testing.T) {
	t.Parallel()
	if _, err := Status(context.Background(), t.TempDir()); err == nil {
		t.Fatal("Status outside a repository succeeded")
	}
}
