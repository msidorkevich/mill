package config

import (
	"strings"
	"testing"
	"time"
)

func TestCIProbeTimeoutConfigDefault(t *testing.T) {
	t.Parallel()
	if got := Default().CIProbeTimeout.Duration; got != 30*time.Minute {
		t.Fatalf("Default().CIProbeTimeout = %s, want 30m", got)
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CIProbeTimeout.Duration != 30*time.Minute {
		t.Fatalf("ci_probe_timeout of an empty config = %s, want 30m", cfg.CIProbeTimeout)
	}
	if cfg, err = Parse(`ci_probe_timeout = "45s"`); err != nil {
		t.Fatal(err)
	}
	if cfg.CIProbeTimeout.Duration != 45*time.Second {
		t.Fatalf("ci_probe_timeout = %s, want 45s", cfg.CIProbeTimeout)
	}
}

func TestCIProbeTimeoutConfigRejectsInvalidDurations(t *testing.T) {
	t.Parallel()
	for _, v := range []string{`"0s"`, `"-1m"`, `"soon"`, `"30"`, `30`} {
		_, err := Parse("ci_probe_timeout = " + v)
		if err == nil || !strings.Contains(err.Error(), "ci_probe_timeout") {
			t.Errorf("ci_probe_timeout = %s: Parse err = %v, want a ci_probe_timeout error", v, err)
		}
	}
}
