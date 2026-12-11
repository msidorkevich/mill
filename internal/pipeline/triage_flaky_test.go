package pipeline

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestFlakyGateEventNamesTheTestsAndTheFirstRun(t *testing.T) {
	t.Parallel()
	cmd, counter := runScript(t, "i=0; while [ $i -lt 30 ]; do echo noise$i; i=$((i+1)); done\n"+goFails("TestA"))
	e := setup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, oneAttempt)
	flakyBlockBase(t, e, "TestA")
	e.task(t, "named")
	if out := e.run(t, "named"); out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	assertRuns(t, e, "named", counter, 2)
	evs := e.events(t, "named", "gate-flaky")
	if len(evs) != 1 {
		t.Fatalf("gate-flaky events = %v", evs)
	}
	if got := flakyTestsOf(t, evs[0], cmd); !slices.Equal(got, []string{"TestA"}) {
		t.Errorf("flaky tests = %v, want TestA", got)
	}
	runs, _ := evs[0]["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("runs = %v, want one", evs[0]["runs"])
	}
	r := runs[0].(map[string]any)
	tail, _ := r["tail"].(string)
	if r["command"] != cmd || !strings.Contains(tail, "--- FAIL: TestA") || strings.Count(tail, "\n") != 19 {
		t.Errorf("run = %v, want the last 20 lines of the first run of %q", r, cmd)
	}
	log, _ := r["log"].(string)
	if b, err := os.ReadFile(log); err != nil || !strings.Contains(string(b), "--- FAIL: TestA") {
		t.Errorf("log %q = %q, %v; want the first run's log", log, b, err)
	}
	if want := "flaky tests of `" + cmd + "`: TestA\n"; !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
}
