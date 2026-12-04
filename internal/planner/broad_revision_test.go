package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/runner"
)

// brvToolchain is a Go project's rules for broad task checks, written out here so the tests
// do not depend on any built-in profile.
var brvToolchain = plan.Toolchain{
	Covering:    []config.CheckRule{{Pattern: `^make check\b`}, {Pattern: `go test (.* )?\./\.\.\.`}},
	Broad:       []config.CheckRule{{Pattern: `(^|[;&|]\s*)go test\b`, Except: `\s-{1,2}run[\s=]`}},
	NarrowCheck: "go test -run 'TestName' ./pkg/",
}

// brvPlan returns a one-task plan whose task check is check.
func brvPlan(check string) string {
	return `{"goal": "Add greeting", "assumptions": [], "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "do a", "acceptance": ["a works"],
   "checks": ["` + check + `"], "owns": ["a.go"], "depends_on": [], "size": "S", "complexity": "medium", "complexity_reason": "ordinary logic"}]}`
}

func brvOptions(t *testing.T, f *runner.Fake) (Options, *strings.Builder) {
	o := options(t, f)
	o.CheckCmd = "make check"
	o.PlanRules = brvToolchain
	var log strings.Builder
	o.Log = &log
	return o, &log
}

func TestBroadCheckPlanIsRevisedOnceAndRevisedPlanKept(t *testing.T) {
	t.Parallel()
	broad, narrow := brvPlan("go test ./a/"), brvPlan("go test -run TestA ./a/")
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(broad, 0.5), step(narrow, 0.25), step(brvPlan("go test ./b/"), 0)}})
	o, _ := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Usage.CostUSD != 0.75 || res.Usage.InputTokens != 20 || res.Revision != RevisionKept {
		t.Errorf("result = %+v", res)
	}
	if got := res.Plan.Tasks[0].Checks; len(got) != 1 || got[0] != "go test -run TestA ./a/" || string(res.Raw) != narrow {
		t.Errorf("plan checks = %q, raw = %s; want the revised plan", got, res.Raw)
	}
	calls := f.Calls()
	if len(calls) != 2 {
		t.Fatalf("%d calls, want 2", len(calls))
	}
	p := calls[1].Prompt
	for _, want := range []string{
		"# Broad task checks in your plan",
		strings.TrimSpace(broad),
		`task "a" check "go test ./a/" is a broad test run (matches broad_checks)`,
		"Narrow only those checks so that each runs only its own task's tests. Change nothing else",
		"return the whole plan",
		"Example of a narrow check: `go test -run 'TestName' ./pkg/`",
		"add a greeting",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("revision prompt missing %q:\n%s", want, p)
		}
	}
	if strings.Contains(calls[0].Prompt, "# Broad task checks in your plan") {
		t.Error("first prompt contains the revision section")
	}
	if calls[1].LogDir == "" || !strings.HasSuffix(calls[1].LogDir, "/revise") {
		t.Errorf("revision log dir = %q, want <LogDir>/revise", calls[1].LogDir)
	}
}

func TestBroadCheckInvalidRevisionKeepsFirstPlan(t *testing.T) {
	t.Parallel()
	broad := brvPlan("go test ./a/")
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(broad, 0.5), step(invalidPlan, 0.25)}})
	o, log := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Usage.CostUSD != 0.75 || res.Revision != RevisionRejected || len(res.RevisionProblems) == 0 {
		t.Errorf("result = %+v", res)
	}
	if string(res.Raw) != broad || res.Plan.Tasks[0].Checks[0] != "go test ./a/" {
		t.Errorf("raw = %s, want the first plan", res.Raw)
	}
	if w := res.Plan.BroadCheckWarnings(o.CheckCmd, o.PlanRules); len(w) != 1 {
		t.Errorf("broad-check warnings = %q, want the first plan's one warning", w)
	}
	if !strings.Contains(log.String(), "keeping the first plan") {
		t.Errorf("log = %q, want a line saying the first plan is kept", log.String())
	}
}

func TestBroadCheckFailedRevisionCallKeepsFirstPlan(t *testing.T) {
	t.Parallel()
	broad := brvPlan("go test ./a/")
	f := runner.NewFake(runner.Script{runner.RolePlanner: {step(broad, 0.5), {Error: "boom"}}})
	o, log := brvOptions(t, f)
	res, err := Generate(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if res.Calls != 2 || res.Revision != RevisionRejected || string(res.Raw) != broad ||
		len(res.RevisionProblems) != 1 || !strings.Contains(res.RevisionProblems[0], "boom") {
		t.Errorf("result = %+v", res)
	}
	if !strings.Contains(log.String(), "revising broad task checks failed") || !strings.Contains(log.String(), "keeping the first plan") {
		t.Errorf("log = %q", log.String())
	}
}

func TestBroadCheckRevisionSkippedWithoutWarnings(t *testing.T) {
	t.Parallel()
	for name, mod := range map[string]func(*Options){
		"narrow checks":     func(*Options) {},
		"empty toolchain":   func(o *Options) { o.PlanRules = plan.Toolchain{} },
		"uncovered checker": func(o *Options) { o.CheckCmd = "go vet ./pkg/" },
	} {
		check := "go test -run TestA ./a/"
		if name != "narrow checks" {
			check = "go test ./a/"
		}
		f := runner.NewFake(runner.Script{runner.RolePlanner: {step(brvPlan(check), 0.5), step(brvPlan("go test -run X ./a/"), 0)}})
		o, _ := brvOptions(t, f)
		mod(&o)
		res, err := Generate(context.Background(), o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Calls != 1 || len(f.Calls()) != 1 || res.Revision != RevisionNone || res.RevisionProblems != nil {
			t.Errorf("%s: result = %+v, %d calls", name, res, len(f.Calls()))
		}
	}
}
