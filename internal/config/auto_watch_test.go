package config

import (
	"strings"
	"testing"
)

func TestAutoWatchConfigDefaultsToTrueAndCanBeTurnedOff(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AutoWatch {
		t.Error("auto_watch defaults to false, want true")
	}
	cfg, err = Parse("auto_watch = false\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AutoWatch {
		t.Error("auto_watch = false parsed as true")
	}
	if !strings.Contains(DefaultTOML, "# auto_watch = true") {
		t.Error("DefaultTOML lacks # auto_watch = true")
	}
}
