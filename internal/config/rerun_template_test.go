package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/profile"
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
		{
			"stress lacks {tests}",
			`rerun = { match = "(?P<args>.*)", cmd = "x", stress = "make stress PKGS='{args}'" }`,
			`rerun.stress: "make stress PKGS='{args}'" has no {tests} placeholder; add it, e.g. "make stress TESTS={tests} PKGS='{args}'", or remove rerun.stress`,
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

func TestRerunStressLoadsAndKeepsValue(t *testing.T) {
	t.Parallel()
	text := `rerun = { match = "(?P<args>.*)", cmd = "go test -run '{tests}' {args}", stress = "make stress TESTS={tests} PKGS='{args}'" }`
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if r := cfg.Rerun; r == nil || r.Stress != "make stress TESTS={tests} PKGS='{args}'" || r.Cmd != "go test -run '{tests}' {args}" {
		t.Fatalf("rerun = %+v, want stress kept and cmd unchanged", r)
	}
}

func TestRerunWithoutStressLeavesItEmpty(t *testing.T) {
	t.Parallel()
	text := `rerun = { match = "(?P<args>.*)", cmd = "go test -run '{tests}' {args}" }`
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if r := cfg.Rerun; r == nil || r.Stress != "" {
		t.Fatalf("rerun = %+v, want no stress command", r)
	}
}

func TestProfilesDoNotSetRerunStress(t *testing.T) {
	t.Parallel()
	// The profiles come from the binary (profile.Text), not ../profile on disk: Go hashes an
	// opened repository file by its absolute path, so reading it would miss the test cache in
	// every other worktree.
	names := profile.Names()
	if len(names) == 0 {
		t.Fatal("profile.Names returned no built-in profile")
	}
	for _, name := range names {
		text, err := profile.Text(name)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, "stress") {
			t.Errorf("profile %s.toml sets a stress rerun; remove it so only the project config opts in", name)
		}
	}
}
