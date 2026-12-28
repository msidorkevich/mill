package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCIStartGraceDefaultIsTenMinutes(t *testing.T) {
	t.Parallel()
	if got := Default().CIStartGrace.Duration; got != 10*time.Minute {
		t.Fatalf("default ci_start_grace = %s, want 10m", got)
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIStartGrace.Duration != 10*time.Minute {
		t.Fatalf("ci_start_grace of an empty config = %s, want 10m", cfg.CIStartGrace)
	}
}

func TestCIStartGraceOverrideLoadsFromFile(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(`ci_start_grace = "3m"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.CIStartGrace.Duration != 3*time.Minute {
		t.Fatalf("ci_start_grace = %s, want 3m", cfg.CIStartGrace)
	}
}

func TestCIStartGraceMustBePositive(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0s", "-1m"} {
		_, err := Parse(`ci_start_grace = "` + v + `"`)
		if err == nil || !strings.Contains(err.Error(), "ci_start_grace") {
			t.Errorf("ci_start_grace = %s: Parse err = %v, want a ci_start_grace error", v, err)
			continue
		}
		if !strings.Contains(err.Error(), `"10m"`) {
			t.Errorf("ci_start_grace = %s: Parse err = %v, want an example value", v, err)
		}
	}
}

func TestCIStartGraceRejectsUnparseableValue(t *testing.T) {
	t.Parallel()
	_, err := Parse(`ci_start_grace = "soon"`)
	if err == nil {
		t.Fatal("ci_start_grace = \"soon\": Parse succeeded, want an error")
	}
}
