package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHostWorkspaceLoadsFromConfig(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[host]\nworkspace = \"mill\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host.Workspace != "mill" {
		t.Fatalf("host.workspace = %q, want mill", cfg.Host.Workspace)
	}

	cfg, err = Parse("[host]\nkind = \"exec\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host.Workspace != "" {
		t.Fatalf("unset host.workspace = %q, want empty", cfg.Host.Workspace)
	}
	if cfg.Host.Kind != "exec" {
		t.Fatalf("host.kind = %q, want exec; unset workspace must not change other keys", cfg.Host.Kind)
	}
}

func TestHostWorkspaceRejectsBlank(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"   ", "\t"} {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte("[host]\nworkspace = \""+v+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		if err == nil {
			t.Fatalf("workspace = %q: Load succeeded, want an error", v)
		}
		if !strings.Contains(err.Error(), "host.workspace") || !strings.Contains(err.Error(), "label or id") || !strings.Contains(err.Error(), "remove the key") {
			t.Errorf("workspace = %q: err = %v, want an error naming host.workspace and the fix", v, err)
		}
	}
}

func TestDefaultTOMLDocumentsHostWorkspace(t *testing.T) {
	t.Parallel()
	if !strings.Contains(DefaultTOML, "# workspace = \"mill\"") {
		t.Error("DefaultTOML lacks the commented host.workspace line")
	}
}
