package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRerunTemplateRejectsPlaceholderlessTemplate(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{
			"test lacks {test}",
			`rerun = { match = "(?P<args>.*)", cmd = "x", test = "--tests 'x'" }`,
			`rerun.test: "--tests 'x'" has no {test} placeholder; add it, e.g. "--tests '{test}'", or remove rerun.test`,
		},
		{
			"module lacks {module}",
			`rerun = { match = "(?P<args>.*)", cmd = "x", module = ":app:test" }`,
			`rerun.module: ":app:test" has no {module} placeholder; add it, e.g. ":{module}:test", or remove rerun.module`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tt.toml+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Load err = %v, want it to contain %q", err, tt.want)
			}
		})
	}
}

func TestRerunTemplateLoadsAndKeepsValues(t *testing.T) {
	t.Parallel()
	text := `rerun = { match = '^\./gradlew (?P<args>.*)', cmd = "./gradlew {args} {tests}", test = "--tests '{test}'", module = ":{module}:test" }`
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	r := cfg.Rerun
	if r == nil || r.Test != "--tests '{test}'" || r.Module != ":{module}:test" {
		t.Fatalf("rerun = %+v, want test and module kept", r)
	}
}
