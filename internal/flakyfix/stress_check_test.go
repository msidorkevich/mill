package flakyfix

import (
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const stressCheckTemplate = "make stress TESTS={tests} PKGS='{args}'"

// stressCheckPlan returns the task of the valid fix plan of run under a rule with stress.
func stressCheckPlan(t *testing.T, stress string, run gate.FlakyRun) taskspec.Spec {
	t.Helper()
	rule := &config.RerunRule{Cmd: flakyGoalRule.Cmd, Stress: stress}
	seen := Seen{TaskID: "t1", Where: "attempt 1", Runs: []gate.FlakyRun{run}}
	p := fixPlan(flakyGoalConfig(rule), seen, allNames(seen.Runs), map[store.FlakyName]int{})
	if rule.Cmd != flakyGoalRule.Cmd {
		t.Errorf("the configured rule's cmd changed to %q", rule.Cmd)
	}
	if err := p.Validate(plan.Options{}); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if len(p.Tasks) != 1 || p.Tasks[0].Size != "S" || len(p.Tasks[0].Acceptance) > plan.MaxAcceptance {
		t.Fatalf("plan = %+v, want one S task with at most %d acceptance items", p, plan.MaxAcceptance)
	}
	return p.Tasks[0]
}

func TestStressCheckRunsTheFlakyTestsUnderStress(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		tests []string
		alt   string
	}{
		"one test":      {[]string{"TestA"}, "'^(TestA)$'"},
		"several tests": {[]string{"TestA/x", "TestB"}, "'^(TestA|TestB)$'"},
	} {
		t.Run(name, func(t *testing.T) {
			task := stressCheckPlan(t, stressCheckTemplate, flakyGoalRun(c.tests...))
			stress := "make stress TESTS=" + c.alt + " PKGS='example.com/a'"
			if want := []string{"go test -run " + c.alt + " example.com/a", stress}; !reflect.DeepEqual(task.Checks, want) {
				t.Errorf("checks = %q, want %q", task.Checks, want)
			}
			if !strings.Contains(task.Spec, "however slow the machine is") || !strings.Contains(task.Spec, "`"+stress+"`") {
				t.Errorf("spec does not ask to pass under %q:\n%s", stress, task.Spec)
			}
			if got, want := task.Acceptance[len(task.Acceptance)-1], "The test passes under `"+stress+"`."; got != want {
				t.Errorf("last acceptance item = %q, want %q", got, want)
			}
		})
	}
}

func TestStressCheckIsLeftOut(t *testing.T) {
	t.Parallel()
	unnamed := gate.FlakyRun{Cmd: "make check", LogPath: "/runs/t1/gate-1.log", Tail: "boom"}
	for name, c := range map[string]struct {
		stress string
		run    gate.FlakyRun
		checks []string
	}{
		"command without test names": {stressCheckTemplate, unnamed, []string{}},
		"no stress key":              {"", flakyGoalRun("TestA"), []string{"go test -run '^(TestA)$' example.com/a"}},
		"repeats the narrowed check": {flakyGoalRule.Cmd, flakyGoalRun("TestA"), []string{"go test -run '^(TestA)$' example.com/a"}},
	} {
		t.Run(name, func(t *testing.T) {
			task := stressCheckPlan(t, c.stress, c.run)
			if !reflect.DeepEqual(task.Checks, c.checks) {
				t.Errorf("checks = %q, want %q", task.Checks, c.checks)
			}
			if strings.Contains(task.Spec, "however slow") || len(task.Acceptance) != 3 {
				t.Errorf("spec or acceptance mention a stress check:\n%s\n%q", task.Spec, task.Acceptance)
			}
		})
	}
}
