package pipeline_test

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const mcdX = "package pkg\n\nconst X = %d\n"

// mcdSetup is mergeCheckSetup with a second goal whose tasks are given with their dependencies
// (task id -> dependency ids) and scripts (task id -> script), all in pkg/.
func mcdSetup(t *testing.T, deps map[string][]string, scripts map[string]runner.Script) *mergeCheckEnv {
	t.Helper()
	script := runner.FakeScript{Tasks: map[string]runner.Script{}}
	e := mergeCheckSetup(t, "true", script)
	ctx := context.Background()
	pl := plan.Plan{Goal: "dependents", Assumptions: []string{}}
	for _, id := range []string{"a", "b", "c", "d"} {
		if _, ok := scripts[id]; !ok {
			continue
		}
		d := deps[id]
		if d == nil {
			d = []string{}
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
			Acceptance: []string{"works"}, Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: d})
	}
	g, err := e.s.CreateGoal(ctx, "dependents", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e.goal = g.ID
	for id, sc := range scripts {
		script.Tasks[e.id(id)] = sc
	}
	e.p.Runner = runner.NewFake(script)
	return e
}

// mcdTwice is a script whose task is written twice: the second attempt follows a send back.
func mcdTwice(first, second map[string]string) runner.Script {
	return runner.Script{
		runner.RoleImplementer: {mcImpl(first), mcImpl(second)},
		runner.RoleVerifier:    {mcPass(), mcPass()},
	}
}

// mcdReopen sends the verified task back to pending, as a review would.
func mcdReopen(t *testing.T, e *mergeCheckEnv, short string) {
	t.Helper()
	if err := e.s.RequestChanges(context.Background(), e.id(short), 1, []prompt.Finding{{Source: "review", Issue: "change it"}}, "change it"); err != nil {
		t.Fatal(err)
	}
}

func mcdX1(n int) map[string]string {
	return map[string]string{"pkg/x.go": strings.Replace(mcdX, "%d", string(rune('0'+n)), 1)}
}

func TestMergeCheckLeavesOutDirectDependent(t *testing.T) {
	t.Parallel()
	e := mcdSetup(t, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": mcdTwice(mcdX1(1), mcdX1(3)),
		"b": mcTask(mcdX1(2)),
	})
	mccVerify(t, e, "a")
	mccVerify(t, e, "b")
	mcdReopen(t, e, "a")
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a outcome = %+v, want verified: its dependent b must not be merged\n%s", out, e.out)
	}
	if strings.Contains(e.out.String(), e.id("a")+" a2 merge check") {
		t.Errorf("a was merge-checked with its dependent:\n%s", e.out)
	}
	if len(e.events(t, "a", pipeline.MergeCheckFailedEvent)) != 0 {
		t.Error("a has a merge-check-failed event")
	}
}

func TestMergeCheckLeavesOutTransitiveDependent(t *testing.T) {
	t.Parallel()
	e := mcdSetup(t, map[string][]string{"b": {"a"}, "c": {"b"}}, map[string]runner.Script{
		"a": mcdTwice(mcdX1(1), mcdX1(3)),
		"b": mcTask(map[string]string{"pkg/b.go": "package pkg\n"}),
		"c": mcTask(mcdX1(2)),
	})
	mccVerify(t, e, "a")
	mccVerify(t, e, "b")
	mccVerify(t, e, "c")
	mcdReopen(t, e, "a")
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Fatalf("a outcome = %+v, want verified: its transitive dependent c must not be merged\n%s", out, e.out)
	}
	if strings.Contains(e.out.String(), e.id("a")+" a2 merge check") {
		t.Errorf("a was merge-checked with a dependent:\n%s", e.out)
	}
}

func TestMergeCheckStillMergesUnrelatedSiblingWhenDependentsExist(t *testing.T) {
	t.Parallel()
	e := mcdSetup(t, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": mcdTwice(mcdX1(1), map[string]string{"pkg/x.go": strings.Replace(mcdX, "%d", "3", 1), "pkg/d.go": "package pkg\n\nconst D = 1\n"}),
		"b": mcTask(mcdX1(2)),
		"d": mcTask(map[string]string{"pkg/d.go": "package pkg\n\nconst D = 2\n"}),
	})
	mccVerify(t, e, "a")
	mccVerify(t, e, "b")
	mccVerify(t, e, "d")
	mcdReopen(t, e, "a")
	if out := e.run(t, "a"); out.Status != pipeline.OutcomeReopened {
		t.Fatalf("a outcome = %+v, want %s: it conflicts with d\n%s", out, pipeline.OutcomeReopened, e.out)
	}
	findings, err := pipeline.LastFindings(context.Background(), e.s, e.id("a"))
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 || !strings.Contains(findings[0].Issue, e.id("d")) || strings.Contains(findings[0].Issue, e.id("b")) ||
		!strings.Contains(findings[0].Issue, "conflicts in pkg/d.go") {
		t.Errorf("findings = %+v, want one naming %s and pkg/d.go, not %s", findings, e.id("d"), e.id("b"))
	}
}
