package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestBatteryDefaultsAreOnAndFloorAt20(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if !cfg.BatteryMode {
		t.Error("Default() BatteryMode = false, want true")
	}
	if cfg.BatteryMinLevel != 20 {
		t.Errorf("Default() BatteryMinLevel = %d, want 20", cfg.BatteryMinLevel)
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.BatteryMode || cfg.BatteryMinLevel != 20 {
		t.Errorf("empty file gives battery_mode = %v, battery_min_level = %d; want true, 20", cfg.BatteryMode, cfg.BatteryMinLevel)
	}
}

func TestBatteryKeysParseFromFile(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("battery_mode = false\nbattery_min_level = 55\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.BatteryMode {
		t.Error("battery_mode = false parsed as true")
	}
	if cfg.BatteryMinLevel != 55 {
		t.Errorf("battery_min_level = 55 parsed as %d", cfg.BatteryMinLevel)
	}
}

func TestBatteryMinLevelZeroTurnsFloorOff(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("battery_min_level = 0\n")
	if err != nil {
		t.Fatalf("battery_min_level = 0 rejected: %v", err)
	}
	if cfg.BatteryMinLevel != 0 {
		t.Errorf("battery_min_level = 0 parsed as %d", cfg.BatteryMinLevel)
	}
}

func TestBatteryMinLevelBoundsAccepted(t *testing.T) {
	t.Parallel()
	for _, want := range []int{0, 100} {
		cfg, err := Parse("battery_min_level = " + strconv.Itoa(want) + "\n")
		if err != nil {
			t.Errorf("battery_min_level = %d rejected: %v", want, err)
			continue
		}
		if cfg.BatteryMinLevel != want {
			t.Errorf("battery_min_level = %d parsed as %d", want, cfg.BatteryMinLevel)
		}
	}
}

func TestBatteryMinLevelOutOfRangeFailsValidation(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"-1", "101", "250"} {
		_, err := Parse("battery_min_level = " + v + "\n")
		if err == nil {
			t.Errorf("battery_min_level = %s accepted, want a validation error", v)
			continue
		}
		msg := err.Error()
		for _, want := range []string{"battery_min_level", "between 0 and 100", "got " + v} {
			if !strings.Contains(msg, want) {
				t.Errorf("battery_min_level = %s: error %q lacks %q", v, msg, want)
			}
		}
	}
}

func TestBatteryDefaultTOMLDocumentsKeysAsLive(t *testing.T) {
	t.Parallel()
	for _, line := range []string{
		"# battery_mode = true",
		"# battery_min_level = 20",
	} {
		if !strings.Contains(DefaultTOML, line) {
			t.Errorf("DefaultTOML lacks %q", line)
		}
	}
	for _, key := range []string{"battery_mode", "battery_min_level"} {
		i := strings.Index(DefaultTOML, "# "+key+" =")
		if i < 0 {
			t.Errorf("DefaultTOML lacks a comment line for %s", key)
			continue
		}
		end := strings.Index(DefaultTOML[i:], "\n")
		if !strings.Contains(DefaultTOML[i:i+end], "read live") {
			t.Errorf("DefaultTOML line for %s does not say it is read live", key)
		}
	}
}
