package flakyfix

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

// ffStack is the output of a test that panicked in helper, called by test from file.
func ffStack(pkg, test, file, helper string) string {
	return "panic: boom\n\ngoroutine 7 [running]:\n" +
		pkg + "." + helper + "(0xc000)\n\t/src/a/lib.go:10 +0x1\n" +
		pkg + "." + test + "(0xc000)\n\t/src/a/" + file + ":20 +0x2\n" +
		"testing.tRunner(0xc000)\n\t/usr/lib/go/testing.go:1 +0x3\n"
}

// ffRun is a failed run of `make check` in which test of pkg failed with output.
func ffRun(pkg, test, output string) gate.FlakyRun {
	return gate.FlakyRun{Cmd: "make check", Tests: []string{test}, LogPath: "/runs/t1/gate-1.log", Tail: "boom",
		Failed: []gate.TestCase{{Name: test, Package: pkg, Output: output, File: "go.json"}}}
}

func ffOpenGoals(t *testing.T, s *store.Store) []store.FlakyFixGoal {
	t.Helper()
	gs, err := s.OpenFlakyFixGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return gs
}

func TestFoldSamePackageAndCallPathAddsToOpenGoal(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := flakyGoalPropose(t, s, cfg, ffRun("example.com/a", "TestOne", ffStack("a", "TestOne", "one_test.go", "helper")))
	if first.New == "" {
		t.Fatalf("first = %+v, want a new goal", first)
	}
	second := flakyGoalPropose(t, s, cfg, ffRun("example.com/a", "TestTwo", ffStack("a", "TestOne", "two_test.go", "helper")))
	if second.New != "" || len(second.Goals) != 1 || second.Goals[0] != first.New {
		t.Fatalf("second = %+v, want folded into %s", second, first.New)
	}
	if len(second.Folded) != 1 || second.Folded[0].Goal != first.New {
		t.Fatalf("Folded = %+v", second.Folded)
	}
	line := second.Folded[0].String()
	if !strings.HasPrefix(line, "added to "+first.New+" (same cause: ") || !strings.Contains(line, "call path") {
		t.Fatalf("line = %q", line)
	}
	if gs := ffOpenGoals(t, s); len(gs) != 1 {
		t.Fatalf("open goals = %+v, want one", gs)
	}
	g, err := s.GetGoal(context.Background(), first.New)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(g.Plan), "TestTwo") {
		t.Fatalf("the plan does not mention the folded failure: %s", g.Plan)
	}
}

func TestFoldSameTestFileWithOtherTestName(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := flakyGoalPropose(t, s, cfg, ffRun("example.com/a", "TestOne", ffStack("a", "TestOne", "x_test.go", "helper")))
	second := flakyGoalPropose(t, s, cfg, ffRun("example.com/a", "TestTwo", ffStack("a", "TestTwo", "x_test.go", "other")))
	if second.New != "" || len(second.Folded) != 1 || second.Folded[0].Goal != first.New {
		t.Fatalf("second = %+v, want folded into %s", second, first.New)
	}
	if !strings.Contains(second.Folded[0].Why, "x_test.go") {
		t.Fatalf("why = %q, want the test file", second.Folded[0].Why)
	}
}

func TestFoldDifferentPackageAndFileDraftsNewGoal(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := flakyGoalPropose(t, s, cfg, ffRun("example.com/a", "TestOne", ffStack("a", "TestOne", "x_test.go", "helper")))
	second := flakyGoalPropose(t, s, cfg, ffRun("example.com/b", "TestTwo", ffStack("b", "TestTwo", "y_test.go", "other")))
	if second.New == "" || second.New == first.New || len(second.Folded) != 0 {
		t.Fatalf("second = %+v, want a new goal", second)
	}
}

func TestFoldIntoOldestOfTwoMatchingGoals(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	a := flakyGoalPropose(t, s, cfg, ffRun("example.com/b", "TestOne", ffStack("b", "TestOne", "x_test.go", "h1")))
	b := flakyGoalPropose(t, s, cfg, ffRun("example.com/b", "TestTwo", ffStack("b", "TestTwo", "y_test.go", "h2")))
	if a.New == "" || b.New == "" {
		t.Fatalf("a = %+v, b = %+v", a, b)
	}
	// Same file as the first goal and same package and call path as the second.
	p := flakyGoalPropose(t, s, cfg, ffRun("example.com/b", "TestThree", ffStack("b", "TestTwo", "x_test.go", "h2")))
	if p.New != "" || len(p.Folded) != 1 || p.Folded[0].Goal != a.New {
		t.Fatalf("p = %+v, want folded into the oldest, %s", p, a.New)
	}
}
