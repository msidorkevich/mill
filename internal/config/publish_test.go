package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPublishDefaultsToAuto(t *testing.T) {
	t.Parallel()
	def := Default()
	if def.Publish != "auto" {
		t.Fatalf("Default().Publish = %q, want %q", def.Publish, "auto")
	}
	if !def.AutoPublish() {
		t.Fatalf("Default().AutoPublish() = false, want true")
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoPublish() {
		t.Fatalf("config without publish key: AutoPublish() = false, want true")
	}
}

func TestPublishManualLoadsAndDisablesAutoPublish(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`publish = "manual"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Publish != "manual" {
		t.Fatalf("Publish = %q, want %q", cfg.Publish, "manual")
	}
	if cfg.AutoPublish() {
		t.Fatalf("AutoPublish() = true with publish = \"manual\", want false")
	}
}

func TestPublishStackedDefaultsToFalseAndLoadsTrue(t *testing.T) {
	t.Parallel()
	if Default().PublishStacked {
		t.Fatalf("Default().PublishStacked = true, want false")
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.PublishStacked {
		t.Fatalf("config without publish_stacked key: PublishStacked = true, want false")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("publish_stacked = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.PublishStacked {
		t.Fatalf("publish_stacked = true loaded as PublishStacked = false, want true")
	}
	found := false
	for _, k := range AcceptedKeys() {
		if k == "publish_stacked" {
			found = true
		}
	}
	if !found {
		t.Fatalf("AcceptedKeys() does not list publish_stacked")
	}
}

func TestPublishUnknownValueFailsLoad(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`publish = "sometimes"`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path)
	if err == nil {
		t.Fatalf("Load with publish = \"sometimes\" succeeded, want an error")
	}
	msg := err.Error()
	for _, want := range []string{"publish", `"sometimes"`, "auto|manual"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not contain %q", msg, want)
		}
	}
}

func TestDefaultTOMLDocumentsPublish(t *testing.T) {
	t.Parallel()
	if !strings.Contains(DefaultTOML, `# publish = "auto"`) {
		t.Errorf("DefaultTOML does not document publish")
	}
	cfg, err := Parse(DefaultTOML)
	if err != nil {
		t.Fatalf("DefaultTOML does not parse: %v", err)
	}
	if cfg.Publish != Default().Publish {
		t.Fatalf("DefaultTOML publish = %q, want %q", cfg.Publish, Default().Publish)
	}
}
