package hooks_test

import (
	"embed"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/hooks"
)

//go:embed testdata
var embeddedTestdata embed.FS

// embeddedScript returns the text of the shipped script name, such as "github/pr.sh".
func embeddedScript(t *testing.T, name string) []byte {
	t.Helper()
	data, err := hooks.Scripts.ReadFile(name)
	if err != nil {
		t.Fatalf("read embedded script %s: %v", name, err)
	}
	return data
}

// embeddedScriptDir writes the shipped script name under a new temporary directory, at the
// same relative path, and returns that directory. The file is not executable: run it as
// `sh <file>`.
func embeddedScriptDir(t *testing.T, name string) string {
	t.Helper()
	dir := t.TempDir()
	file := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	if err := os.WriteFile(file, embeddedScript(t, name), 0o644); err != nil {
		t.Fatalf("write script %s: %v", name, err)
	}
	return dir
}

// embeddedScriptFile writes the shipped script name to a temporary file and returns its path.
func embeddedScriptFile(t *testing.T, name string) string {
	t.Helper()
	return filepath.Join(embeddedScriptDir(t, name), filepath.FromSlash(name))
}

// embeddedFixture decodes the embedded testdata/<forge>/pr-comments/<name> into v.
func embeddedFixture(t *testing.T, forge, name string, v any) {
	t.Helper()
	data, err := embeddedTestdata.ReadFile(path.Join("testdata", forge, "pr-comments", name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
}
