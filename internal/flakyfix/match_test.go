package flakyfix

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

const mogMakeFail = "make: *** [Makefile:12: lint-workflows] Error 1\n"

// mogBareFail is a go test package that failed without naming a test (a build error).
const mogBareFail = "# example.com/b\nb.go:3:1: syntax error\nFAIL\texample.com/b [build failed]\n"

// mogSumPkgFail is a gotestsum summary naming TestA and a package failure with no test.
const mogSumPkgFail = "2026-12-29T07:00:00.000Z === FAIL: example.com/a TestA (0.01s)\n" +
	"=== FAIL: example.com/b (0.00s)\nmake: *** [Makefile:5: test] Error 1\n"

// mogSumPkgX is gotestsum output naming TestA and a failed package line with no test.
const mogSumPkgX = "✖  example.com/b (0.01s)\n=== FAIL: example.com/a TestA (0.01s)\n" +
	"make: *** [Makefile:5: test] Error 1\n"

// mogGate is a failed gate whose one command failed with tail.
func mogGate(tail string) gate.Result {
	return gate.Result{Commands: []gate.CmdResult{{Cmd: "make check", Exit: 2, Tail: tail}}}
}

func mogTestTail(pkg string, tests ...string) string {
	out := ""
	for _, n := range tests {
		out += "--- FAIL: " + n + " (0.01s)\n"
	}
	return out + "FAIL\t" + pkg + "\t0.1s\nmake: *** [Makefile:5: test] Error 1\n"
}

// mogDraft drafts a fix goal for runs and returns its id.
func mogDraft(t *testing.T, s *store.Store, runs ...gate.FlakyRun) string {
	t.Helper()
	p := flakyGoalPropose(t, s, flakyGoalConfig(flakyGoalRule), runs...)
	if p.New == "" {
		t.Fatal("Propose created no goal")
	}
	return p.New
}

func TestGateFailuresExtractsTestsAndMakeTarget(t *testing.T) {
	tests := []struct {
		name    string
		res     gate.Result
		nTests  int
		targets []string
		undec   bool
	}{
		{"tests", mogGate(mogTestTail("example.com/a", "TestA", "TestB")), 2, nil, false},
		{"target", mogGate(mogMakeFail), 0, []string{"lint-workflows"}, false},
		{"gnu form without file", mogGate("make: *** [lint] Error 2\n"), 0, []string{"lint"}, false},
		{"recursive make", mogGate("make[1]: *** [lint] Error 1\nmake: *** [check] Error 2\n"), 0, []string{"lint", "check"}, false},
		{"gotestsum tests", mogGate("\x1b[31m=== FAIL: example.com/a TestA (0.01s)\x1b[0m\n"), 1, nil, false},
		{"tests with a bare package failure", mogGate(mogTestTail("example.com/a", "TestA") + mogBareFail), 0, []string{"test"}, false},
		{"gotestsum package failure", mogGate(mogSumPkgFail), 0, []string{"test"}, false},
		{"gotestsum failed package line", mogGate(mogSumPkgX), 0, []string{"test"}, false},
		{"unparsable", mogGate("boom\n"), 0, nil, true},
		{"passed", gate.Result{Passed: true}, 0, nil, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := GateFailures(tc.res)
			if len(f.Tests) != tc.nTests || f.Undecided != tc.undec {
				t.Fatalf("got %+v, want %d tests, undecided %v", f, tc.nTests, tc.undec)
			}
			if tc.targets != nil && (len(f.Targets) != 1 || len(f.Targets[0]) != len(tc.targets) || f.Targets[0][0] != tc.targets[0]) {
				t.Errorf("targets = %v, want %v", f.Targets, tc.targets)
			}
		})
	}
}

func TestOpenGoalForMatchesOnlyFullCoverage(t *testing.T) {
	cmdRun := gate.FlakyRun{Cmd: "make lint-workflows", LogPath: "/runs/t1/gate-1.log", Tail: "boom"}
	tests := []struct {
		name  string
		runs  []gate.FlakyRun
		tail  string
		after func(t *testing.T, s *store.Store, id string)
		match bool
	}{
		{"matching tests", []gate.FlakyRun{flakyGoalRun("TestA", "TestB")}, mogTestTail("example.com/a", "TestA", "TestB"), nil, true},
		{"subtest of a covered test", []gate.FlakyRun{flakyGoalRun("TestA")}, mogTestTail("example.com/a", "TestA/sub"), nil, true},
		{"partly covered", []gate.FlakyRun{flakyGoalRun("TestA")}, mogTestTail("example.com/a", "TestA", "TestC"), nil, false},
		{"matching make target", []gate.FlakyRun{cmdRun}, mogMakeFail, nil, true},
		{"unrelated target", []gate.FlakyRun{cmdRun}, "make: *** [Makefile:3: vet] Error 1\n", nil, false},
		{"unparsable output", []gate.FlakyRun{flakyGoalRun("TestA")}, "boom\n", nil, false},
		{"go test package failure without a named test", []gate.FlakyRun{flakyGoalRun("TestA")},
			mogTestTail("example.com/a", "TestA") + mogBareFail, nil, false},
		{"gotestsum package failure without a named test", []gate.FlakyRun{flakyGoalRun("TestA")},
			mogSumPkgFail, nil, false},
		{"gotestsum failed package line without a named test", []gate.FlakyRun{flakyGoalRun("TestA")},
			mogSumPkgX, nil, false},
		{"dropped goal", []gate.FlakyRun{flakyGoalRun("TestA")}, mogTestTail("example.com/a", "TestA"),
			func(t *testing.T, s *store.Store, id string) {
				flakyGoalTask(t, s, id)
				if _, err := s.DropGoal(context.Background(), id, "test"); err != nil {
					t.Fatal(err)
				}
			}, false},
		{"landed goal", []gate.FlakyRun{flakyGoalRun("TestA")}, mogTestTail("example.com/a", "TestA"),
			func(t *testing.T, s *store.Store, id string) {
				if err := s.SetGoalStatus(context.Background(), id, store.GoalLanded, "test"); err != nil {
					t.Fatal(err)
				}
			}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := flakyGoalNewStore(t)
			id := mogDraft(t, s, tc.runs...)
			if tc.after != nil {
				tc.after(t, s, id)
			}
			g, ok, err := OpenGoalFor(context.Background(), s, GateFailures(mogGate(tc.tail)))
			if err != nil {
				t.Fatal(err)
			}
			if ok != tc.match || (ok && g.ID != id) {
				t.Errorf("got goal %q, matched %v; want matched %v for %s", g.ID, ok, tc.match, id)
			}
		})
	}
}
