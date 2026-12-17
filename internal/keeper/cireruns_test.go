package keeper

import (
	"os"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

// tkfWantReruns fails unless the pass with result res re-published g1/a once, and want are the
// tasks it reports as having their failed CI run again.
func tkfWantReruns(t *testing.T, e *ciFixEnv, res Result, want ...string) {
	t.Helper()
	if n := len(res.Republished) + len(res.Sync.Republished); n != 1 || !slices.Equal(res.CIReruns, want) {
		t.Errorf("re-published %d, CI re-runs = %q; want 1 and %q\n%s", n, res.CIReruns, want, e.out)
	}
}

func TestCIRerunOfAFailureRecordedBeforeThePassIsReported(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "failure", ciFixChecks...)
	if res := e.pass(t); len(res.CI) != 1 || len(res.CIReruns) != 0 {
		t.Fatalf("CI changes = %+v, re-runs = %q; want the failure recorded and no re-run\n%s", res.CI, res.CIReruns, e.out)
	}
	e.moveMain(t, "other.txt", "other\n")
	e.o.Cfg.CIFix = true
	res := e.pass(t)
	if len(res.CI) != 0 {
		t.Fatalf("CI changes = %+v, want none: the failure is already recorded", res.CI)
	}
	tkfWantReruns(t, e, res, taskID)

	// CI has not finished at the new head: the next pass does nothing and reports no re-run.
	if err := os.Remove(e.script); err != nil {
		t.Fatal(err)
	}
	if res := e.pass(t); len(res.Republished) != 0 || len(res.CIReruns) != 0 {
		t.Errorf("second pass: result = %+v, want nothing done", res)
	}
}

func TestCIRerunOfAHandledFailureOnceBaseMovedIsReported(t *testing.T) {
	t.Parallel()
	e, _ := cbmHandled(t)
	e.moveMain(t, "other.txt", "other\n")
	tkfWantReruns(t, e, e.pass(t), taskID)
}

func TestCIRerunOfAnOutdatedPublishedTreeIsReported(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	publishOtherTree(t, e)
	tkfWantReruns(t, e, e.pass(t), taskID)
}

func TestCIFixerRepublishIsNoCIRerun(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	res := e.pass(t)
	if len(res.Fixed) != 1 {
		t.Fatalf("result = %+v, want fixed\n%s", res, e.out)
	}
	tkfWantReruns(t, e, res)
}
