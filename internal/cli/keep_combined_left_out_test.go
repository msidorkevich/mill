package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
)

func TestPrintCombinedNamesLeftOutBranchesWhenCheckRan(t *testing.T) {
	var out bytes.Buffer
	printed := printCombined(&out, keeper.CombinedResult{
		Ran:      true,
		Passed:   true,
		Branches: []string{"g1/a", "g1/b"},
		LeftOut: []keeper.LeftOutBranch{{
			Task:   "g1/child",
			Reason: "its parent landed; waiting to be moved onto master",
		}},
	})
	if !printed {
		t.Fatal("printCombined returned false for a check that ran")
	}
	want := "Combined check: g1/child left out: its parent landed; waiting to be moved onto master.\n" +
		"Combined check: passed (2 branches merged: g1/a, g1/b).\n"
	if got := out.String(); got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrintCombinedNamesLeftOutBranchesWhenNoCheckRan(t *testing.T) {
	var out bytes.Buffer
	printed := printCombined(&out, keeper.CombinedResult{
		LeftOut: []keeper.LeftOutBranch{{
			Task:   "g1/child",
			Reason: "its parent landed; waiting to be moved onto master",
		}},
	})
	if !printed {
		t.Fatal("printCombined returned false although it printed a left-out branch")
	}
	want := "Combined check: g1/child left out: its parent landed; waiting to be moved onto master.\n"
	if got := out.String(); got != want {
		t.Fatalf("output:\n%s\nwant:\n%s", got, want)
	}
}

func TestPrintCombinedPrintsNothingWhenNoCheckRanAndNothingLeftOut(t *testing.T) {
	var out bytes.Buffer
	if printCombined(&out, keeper.CombinedResult{}) {
		t.Fatal("printCombined returned true with nothing to print")
	}
	if got := strings.TrimSpace(out.String()); got != "" {
		t.Fatalf("output = %q, want empty", got)
	}
}
