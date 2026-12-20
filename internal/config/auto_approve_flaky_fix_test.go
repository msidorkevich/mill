package config

import (
	"strings"
	"testing"
)

func TestAutoApproveFlakyFixDefaultsToTrueAndCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoApproveFlakyFix {
		t.Error("auto_approve_flaky_fix defaults to false, want true")
	}
	cfg, err = Parse("auto_approve_flaky_fix = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoApproveFlakyFix {
		t.Error("auto_approve_flaky_fix = false parsed as true")
	}
	if !strings.Contains(DefaultTOML, "# auto_approve_flaky_fix = true") {
		t.Error("DefaultTOML lacks # auto_approve_flaky_fix = true")
	}
}
