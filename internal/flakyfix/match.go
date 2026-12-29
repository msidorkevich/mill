package flakyfix

import (
	"context"
	"os"
	"regexp"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testlog"
)

// Failures is what a failed gate failed on: the failing tests of the commands that name
// tests, and for each other failed command the make targets its output reports as failed.
type Failures struct {
	Tests []FailedTest
	// Targets has one entry per failed command that names no test; the entry lists the
	// targets make reported for it, innermost first.
	Targets [][]string
	// Undecided is true when a failed command names neither a test nor a make target, or
	// the gate did not fail: nothing can be matched.
	Undecided bool
}

// FailedTest is a failing test and the import path of its package ("" when unknown).
type FailedTest = testlog.FailedTest

// makeFail matches `make: *** [Makefile:12: lint-workflows] Error 1` and the forms without
// a file and line (`make: *** [lint] Error 2`, `make[1]: *** [lint] Error 2`).
var makeFail = regexp.MustCompile(`make(?:\[\d+\])?: \*\*\* \[(?:[^\]\s]*:\d+: )?([^\]\s:]+)\] (?:Error \d+|Terminated|Interrupt)`)

// GateFailures extracts the failures of a failed gate result: the failing tests of each
// failed command (from its log, else its tail, parsed by testlog.FailingTests, the parser
// cistatus uses) and, for a command that names no test, the failing make target. A command
// whose output also has a failed package that names no test (a build error, a gotestsum
// "=== FAIL: <pkg>" or "✖  <pkg>" line) is matched by its make target instead.
func GateFailures(res gate.Result) Failures {
	var f Failures
	if res.Passed {
		f.Undecided = true
		return f
	}
	failed := 0
	for _, c := range res.Commands {
		if c.Skipped || (c.Exit == 0 && c.Error == "") {
			continue
		}
		failed++
		text := c.Tail
		if c.LogPath != "" {
			if b, err := os.ReadFile(c.LogPath); err == nil {
				text = string(b)
			}
		}
		if tests, named := testlog.FailingTests(text); named && len(tests) > 0 {
			f.Tests = append(f.Tests, tests...)
			continue
		}
		var targets []string
		for _, m := range makeFail.FindAllStringSubmatch(text, -1) {
			targets = append(targets, m[1])
		}
		if len(targets) == 0 && text != c.Tail {
			for _, m := range makeFail.FindAllStringSubmatch(c.Tail, -1) {
				targets = append(targets, m[1])
			}
		}
		if len(targets) == 0 {
			f.Undecided = true
			continue
		}
		f.Targets = append(f.Targets, targets)
	}
	if failed == 0 {
		f.Undecided = true
	}
	return f
}

// OpenGoalFor returns the oldest open flaky-fix goal that covers every failure of f: each
// failing test is a FlakyTest name of the goal, and each failing make target (of a command
// that names no test) is named by a FlakyCommand of the goal. It returns false when
// nothing was parsed, a failure is not covered, or f is undecided.
func OpenGoalFor(ctx context.Context, s *store.Store, f Failures) (store.FlakyFixGoal, bool, error) {
	if f.Undecided || (len(f.Tests) == 0 && len(f.Targets) == 0) {
		return store.FlakyFixGoal{}, false, nil
	}
	open, err := s.OpenFlakyFixGoals(ctx)
	if err != nil {
		return store.FlakyFixGoal{}, false, err
	}
	for _, g := range open {
		if goalCovers(g, f) {
			return g, true, nil
		}
	}
	return store.FlakyFixGoal{}, false, nil
}

func goalCovers(g store.FlakyFixGoal, f Failures) bool {
	for _, t := range f.Tests {
		if !coversTest(g, t) {
			return false
		}
	}
	for _, targets := range f.Targets {
		ok := false
		for _, t := range targets {
			ok = ok || coversTarget(g, t)
		}
		if !ok {
			return false
		}
	}
	return true
}

// coversTest reports whether g fixes test t, by its top-level name with or without its package.
func coversTest(g store.FlakyFixGoal, t FailedTest) bool {
	top, _, _ := strings.Cut(t.Name, "/")
	if top == "" {
		return false
	}
	for _, n := range g.FlakyNames {
		if n.Kind != store.FlakyTest {
			continue
		}
		if n.Name == top || (t.Pkg != "" && (n.Name == t.Pkg+"."+top || n.Name == t.Pkg+"/"+top)) {
			return true
		}
	}
	return false
}

// coversTarget reports whether g fixes a command that is `make <target>` or the bare target.
func coversTarget(g store.FlakyFixGoal, target string) bool {
	if target == "" {
		return false
	}
	for _, n := range g.FlakyNames {
		if n.Kind != store.FlakyCommand {
			continue
		}
		if c := strings.TrimSpace(n.Name); c == target || c == "make "+target {
			return true
		}
	}
	return false
}
