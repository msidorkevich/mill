package config

import (
	"strings"
	"testing"
)

func TestGCRetentionDaysDefaultsToFourteen(t *testing.T) {
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GCRetentionDays != 14 {
		t.Errorf("gc_retention_days = %d, want 14", cfg.GCRetentionDays)
	}
	cfg, err = Parse("gc_retention_days = 3\n")
	if err != nil || cfg.GCRetentionDays != 3 {
		t.Errorf("gc_retention_days = 3: got %d, %v", cfg.GCRetentionDays, err)
	}
}

func TestGCRetentionDaysBelowOneIsRejected(t *testing.T) {
	for _, v := range []string{"0", "-2"} {
		_, err := Parse("gc_retention_days = " + v + "\n")
		if err == nil || !strings.Contains(err.Error(), "gc_retention_days must be >= 1") {
			t.Errorf("gc_retention_days = %s: err = %v, want the >= 1 error", v, err)
		}
	}
}
