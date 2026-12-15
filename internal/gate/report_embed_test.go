package gate

import (
	"embed"
	"io/fs"
	"testing"
)

// reportEmbedFS holds the report fixtures, so tests read them from the binary and not from the
// working directory.
//
//go:embed testdata/reports
var reportEmbedFS embed.FS

// reportEmbedRead returns the contents of the named report fixture.
func reportEmbedRead(t *testing.T, name string) []byte {
	t.Helper()
	b, err := fs.ReadFile(reportEmbedFS, "testdata/reports/"+name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// reportEmbedNames returns the file names of every report fixture, sorted.
func reportEmbedNames(t *testing.T) []string {
	t.Helper()
	entries, err := fs.ReadDir(reportEmbedFS, "testdata/reports")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}
