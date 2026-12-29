package findingrepeat

import (
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
)

func v(file, issue string) prompt.Finding {
	return prompt.Finding{Source: "verifier", File: file, Issue: issue}
}

func TestRepeatsIdenticalFinding(t *testing.T) {
	f := v("a/b.go", "The error from Close is ignored")
	got := Repeats([]prompt.Finding{f}, []prompt.Finding{f})
	if len(got) != 1 || got[0] != f {
		t.Fatalf("got %v, want the identical finding", got)
	}
}

func TestRepeatsRewordedFindingOnSameFile(t *testing.T) {
	earlier := []prompt.Finding{v("a.go", "error from Close is ignored in Save")}
	cur := []prompt.Finding{v("./a.go", "Save ignores the error from Close")}
	if got := Repeats(cur, earlier); len(got) != 1 {
		t.Fatalf("got %v, want repeat", got)
	}
}

func TestRepeatsBelowThresholdDoesNotRepeat(t *testing.T) {
	earlier := []prompt.Finding{v("a.go", "alpha beta gamma delta")}
	// intersection 1, union 7 => below 0.5
	cur := []prompt.Finding{v("a.go", "alpha epsilon zeta theta iota kappa")}
	if got := Repeats(cur, earlier); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
	// intersection 2, union 4 => exactly 0.5 repeats
	cur = []prompt.Finding{v("a.go", "alpha beta")}
	if got := Repeats(cur, earlier); len(got) != 1 {
		t.Fatalf("got %v, want repeat at 0.5", got)
	}
}

func TestRepeatsSameWordsOnOtherFileDoNotRepeat(t *testing.T) {
	earlier := []prompt.Finding{v("a.go", "error ignored")}
	cur := []prompt.Finding{v("b.go", "error ignored"), v("", "error ignored")}
	if got := Repeats(cur, earlier); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

func TestRepeatsFindingsWithoutFile(t *testing.T) {
	earlier := []prompt.Finding{v("", "missing tests")}
	cur := []prompt.Finding{v("", "missing tests")}
	if got := Repeats(cur, earlier); len(got) != 1 {
		t.Fatalf("got %v, want repeat", got)
	}
}

func TestRepeatsDifferentIssueOnSameFileDoesNotRepeat(t *testing.T) {
	earlier := []prompt.Finding{v("a.go", "error from Close is ignored")}
	cur := []prompt.Finding{v("a.go", "loop variable captured by goroutine")}
	if got := Repeats(cur, earlier); len(got) != 0 {
		t.Fatalf("got %v, want none", got)
	}
}

func TestRepeatsIgnoresOtherSources(t *testing.T) {
	for _, src := range []string{"gate", "mill", "ci", "operator"} {
		o := prompt.Finding{Source: src, File: "a.go", Issue: "same issue text"}
		if got := Repeats([]prompt.Finding{o}, []prompt.Finding{o}); len(got) != 0 {
			t.Fatalf("%s as both sides: got %v", src, got)
		}
		vf := v("a.go", "same issue text")
		if got := Repeats([]prompt.Finding{vf}, []prompt.Finding{o}); len(got) != 0 {
			t.Fatalf("%s earlier matched: got %v", src, got)
		}
		if got := Repeats([]prompt.Finding{o}, []prompt.Finding{vf}); len(got) != 0 {
			t.Fatalf("%s current returned: got %v", src, got)
		}
	}
}

func TestRepeatsEmptyWordSetsAreSimilar(t *testing.T) {
	if got := Repeats([]prompt.Finding{v("a.go", "a b")}, []prompt.Finding{v("a.go", "!!")}); len(got) != 1 {
		t.Fatalf("got %v, want repeat", got)
	}
}
