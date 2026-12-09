package config

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMergeCheckIntervalDefaultsToOneMinute(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MergeCheckInterval.Duration != time.Minute {
		t.Fatalf("merge_check_interval of an empty config = %s, want 1m", cfg.MergeCheckInterval)
	}
}

func TestNeedsBranchesDefaultsToProgressGlob(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"progress/*"}; !reflect.DeepEqual(cfg.NeedsBranches, want) {
		t.Fatalf("needs_branches of an empty config = %q, want %q", cfg.NeedsBranches, want)
	}
}

func TestNeedsBranchesEmptyListDisablesNotes(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("needs_branches = []")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NeedsBranches == nil || len(cfg.NeedsBranches) != 0 {
		t.Fatalf("needs_branches = [] loaded as %q, want an empty list", cfg.NeedsBranches)
	}
}

func TestNeedsBranchesAcceptsValidGlobs(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(`needs_branches = ["notes/*", "release-?"]`)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"notes/*", "release-?"}; !reflect.DeepEqual(cfg.NeedsBranches, want) {
		t.Fatalf("needs_branches = %q, want %q", cfg.NeedsBranches, want)
	}
}

func TestNeedsBranchesRejectsInvalidGlobNamingEntry(t *testing.T) {
	t.Parallel()
	_, err := Parse(`needs_branches = ["["]`)
	if err == nil {
		t.Fatal(`needs_branches = ["["] was accepted, want an error`)
	}
	if !strings.Contains(err.Error(), `needs_branches entry "[" is not a valid glob`) {
		t.Errorf("error %q does not name the bad entry", err)
	}
}
