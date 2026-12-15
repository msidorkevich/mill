package repotest

import (
	"os"
	"path/filepath"
	"testing"
)

// repoRoot returns the module root: the nearest directory above the test's working directory
// that holds go.mod. Failures end the test.
func repoRoot(t testing.TB) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("find the module root: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("find the module root: no go.mod above %s", dir)
		}
		dir = parent
	}
}
