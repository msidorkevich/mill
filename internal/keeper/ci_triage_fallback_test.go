package keeper

import (
	"strings"
	"testing"
)

func TestCITriageLogsBuildFailureLogAsUndecided(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	c := failing("TestMine", "example.test/m")
	c.Log = "FAIL\texample.test/m [build failed]\n"
	e.ciFixScript(t, "failure", c)
	e.pass(t)
	ciTriageSentBack(t, e)
	out := e.out.String()
	if !strings.Contains(out, "g1/a: CI triage cannot decide") || !strings.Contains(out, c.Name) {
		t.Fatalf("output lacks the undecided line naming check %s:\n%s", c.Name, out)
	}
}

func TestCITriageLogsReachFailureOnce(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "exit 3"
	e.ciFixScript(t, "failure", failing("TestOther", "example.test/m/other"))
	e.pass(t)
	ciTriageSentBack(t, e)
	out := e.out.String()
	if n := strings.Count(out, "CI triage cannot decide"); n != 1 {
		t.Fatalf("undecided lines = %d, want 1:\n%s", n, out)
	}
	if !strings.Contains(out, "reach") {
		t.Fatalf("output does not mention the reach:\n%s", out)
	}
	if strings.Contains(out, "cannot tell which packages") {
		t.Fatalf("output has the removed reach line:\n%s", out)
	}
}

func TestCITriageDecidedSendBackLogsNoUndecidedLine(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "echo example.test/m; echo example.test/m/importer"
	e.ciFixScript(t, "failure", failing("TestImporter", "example.test/m/importer"))
	e.pass(t)
	ciTriageSentBack(t, e)
	if out := e.out.String(); strings.Contains(out, "CI triage cannot decide") {
		t.Fatalf("a decided send-back logged an undecided line:\n%s", out)
	}
}
