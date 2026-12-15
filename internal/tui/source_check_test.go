package tui

import (
	"embed"
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

// srcCheckFiles holds the package's own sources, so the source check reads no files from disk.
//
//go:embed *.go
var srcCheckFiles embed.FS

var (
	srcCheckWrites = regexp.MustCompile(`\.(Create|Approve|Set|Update[A-Z]|Start[A-Z]|Finish|Append|Reject|Request|Reset|Save|Mark|Recover|Clear)\w*\(ctx`)
	srcCheckSQL    = regexp.MustCompile(`(?i)\b(SELECT\s.+\sFROM|INSERT\s+INTO|UPDATE\s+\w+\s+SET|DELETE\s+FROM)\b|database/sql|\.DB\(\)`)
)

// srcCheckScan reports each store write call and each SQL statement in the non-test .go files of fsys.
// It fails when fsys holds no non-test .go file, so an empty check never passes.
func srcCheckScan(fsys fs.FS) ([]string, error) {
	var problems []string
	checked := 0
	err := fs.WalkDir(fsys, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := fs.ReadFile(fsys, path)
		if err != nil {
			return err
		}
		checked++
		if loc := srcCheckWrites.FindIndex(b); loc != nil {
			problems = append(problems, fmt.Sprintf("%s calls a store write method: %s", path, b[loc[0]:loc[1]]))
		}
		if loc := srcCheckSQL.FindIndex(b); loc != nil {
			problems = append(problems, fmt.Sprintf("%s contains SQL: %s", path, b[loc[0]:loc[1]]))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if checked == 0 {
		return nil, fmt.Errorf("no non-test .go source file found to check")
	}
	return problems, nil
}

func TestSourceCheckReportsStoreWriteAndSQL(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"view.go":   {Data: []byte("package tui\n\nfunc f(s Store) { s.CreateGoal(ctx, \"x\") }\n")},
		"query.go":  {Data: []byte("package tui\n\nvar q = \"SELECT id FROM goals\"\n")},
		"x_test.go": {Data: []byte("package tui\n\nvar t = \"SELECT id FROM goals\"\n")},
	}
	got, err := srcCheckScan(fsys)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"query.go contains SQL: SELECT id FROM",
		"view.go calls a store write method: .CreateGoal(ctx",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("findings = %q, want %q", got, want)
	}
}

func TestSourceCheckPassesCleanSources(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"view.go": {Data: []byte("package tui\n\nfunc f() {}\n")},
	}
	got, err := srcCheckScan(fsys)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("findings = %q, want none", got)
	}
}

func TestSourceCheckFailsWithoutSourceFiles(t *testing.T) {
	t.Parallel()
	fsys := fstest.MapFS{
		"x_test.go": {Data: []byte("package tui\n")},
	}
	if _, err := srcCheckScan(fsys); err == nil {
		t.Error("check passed with no non-test source file")
	}
}

func TestPackageSourcesAreEmbedded(t *testing.T) {
	t.Parallel()
	if _, err := srcCheckScan(srcCheckFiles); err != nil {
		t.Fatal(err)
	}
}
