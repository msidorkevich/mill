package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fixedValues sets every removed key to the value mill now always uses.
const fixedValues = `start_children_on = "verified"
gate_rerun = true
gate_check_base = true
gate_load_wait = "60m"
merge_check_interval = "1m"
watch_interval = "1m"
[runner]
api_timeout = "15m"
[budget]
count = "billable"
`

var removedKeyNames = []string{"start_children_on", "gate_rerun", "gate_check_base", "budget.count",
	"runner.api_timeout", "gate_load_wait", "merge_check_interval", "watch_interval"}

func TestRemovedKeyWithFixedValueWarns(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(fixedValues), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	warnings := cfg.Warnings()
	if len(warnings) != len(removedKeyNames) {
		t.Fatalf("warnings = %q, want one per removed key (%d)", warnings, len(removedKeyNames))
	}
	for _, key := range removedKeyNames {
		n := 0
		for _, w := range warnings {
			if strings.HasPrefix(w, "config: "+key+" is no longer a setting") {
				n++
				if !strings.Contains(w, "delete the line from .mill/config.toml") {
					t.Errorf("warning %q does not say to delete the key", w)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: %d warnings in %q, want exactly 1", key, n, warnings)
		}
	}
	want := "config: watch_interval is no longer a setting (mill always uses 1m); delete the line from .mill/config.toml"
	if !strings.Contains(strings.Join(warnings, "\n"), want) {
		t.Errorf("warnings = %q, want %q", warnings, want)
	}
	// The fields keep their fixed values.
	clean := cfg
	clean.warnings = nil
	if !reflect.DeepEqual(clean, Default()) {
		t.Errorf("config = %+v, want defaults", clean)
	}
}

func TestRemovedKeyWithOtherValueFails(t *testing.T) {
	t.Parallel()
	tests := []struct{ key, toml, does string }{
		{"start_children_on", `start_children_on = "merged"`, "parents are verified"},
		{"gate_rerun", "gate_rerun = false", "re-runs failed commands once"},
		{"gate_check_base", "gate_check_base = false", "starting point"},
		{"gate_check_base", "gate_check_base = 1", "starting point"},
		{"budget.count", "[budget]\ncount = \"all\"", "billable tokens"},
		{"runner.api_timeout", "[runner]\napi_timeout = \"2m\"", "bounded by 15m"},
		{"gate_load_wait", `gate_load_wait = "90s"`, "waits up to 1h for the load"},
		{"gate_load_wait", `gate_load_wait = "5m"`, "waits up to 1h for the load"},
		{"merge_check_interval", `merge_check_interval = "10s"`, "1m apart"},
		{"watch_interval", `watch_interval = "soon"`, "1m apart"},
	}
	for _, tt := range tests {
		t.Run(tt.toml, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tt.toml)
			if err == nil {
				t.Fatalf("%s loaded, want an error", tt.toml)
			}
			for _, want := range []string{tt.key, "is gone", tt.does, "delete the line from .mill/config.toml"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
		})
	}
}

func TestRemovedKeyDurationComparesByValue(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("watch_interval = \"60s\"\n[runner]\napi_timeout = \"900s\"\n")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if w := cfg.Warnings(); len(w) != 2 {
		t.Fatalf("warnings = %q, want 2", w)
	}
}

func TestRemovedKeysAllReported(t *testing.T) {
	t.Parallel()
	_, err := Parse("gate_rerun = false\nwatch_interval = \"5m\"\ngate_check_base = true\n[budget]\ncount = \"all\"\n")
	if err == nil {
		t.Fatal("loaded, want an error")
	}
	for _, key := range []string{"gate_rerun", "watch_interval", "budget.count"} {
		if !strings.Contains(err.Error(), "config: "+key+" is gone") {
			t.Errorf("error %q does not report %s", err, key)
		}
	}
	if strings.Contains(err.Error(), "gate_check_base") {
		t.Errorf("error %q reports gate_check_base, which is set to its fixed value", err)
	}
}

func TestDefaultTOMLHasNoRemovedKeysAndNoWarnings(t *testing.T) {
	t.Parallel()
	for _, key := range removedKeyNames {
		name := key[strings.LastIndex(key, ".")+1:]
		if strings.Contains(DefaultTOML, name+" =") {
			t.Errorf("DefaultTOML still sets or documents %s", key)
		}
	}
	cfg, err := Parse(RenderDefaultTOML("main"))
	if err != nil {
		t.Fatal(err)
	}
	if w := cfg.Warnings(); len(w) != 0 {
		t.Fatalf("DefaultTOML warnings = %q, want none", w)
	}
}
