package config

import (
	"strings"
	"testing"
)

func TestRestartAtLoginDefaultsToFalseAndCanBeTurnedOn(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RestartAtLogin {
		t.Error("restart_at_login defaults to true, want false")
	}
	cfg, err = Parse("restart_at_login = true\n")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RestartAtLogin {
		t.Error("restart_at_login = true parsed as false")
	}
	if _, err := Parse("restart_at_login = \"yes\"\n"); err == nil {
		t.Error(`restart_at_login = "yes" parsed, want an error`)
	}
	if !strings.Contains(DefaultTOML, "# restart_at_login = false") {
		t.Error("DefaultTOML lacks # restart_at_login = false")
	}
}
