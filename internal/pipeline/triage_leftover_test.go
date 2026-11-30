//go:build unix

package pipeline

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/runner"
)

// tglPhases returns the leftover_killed events of task id that carry a phase, by phase.
func tglPhases(t *testing.T, e *env, id string) map[string][]map[string]any {
	t.Helper()
	out := map[string][]map[string]any{}
	for _, ev := range e.events(t, id, "leftover_killed") {
		if ph, ok := ev["phase"].(string); ok {
			out[ph] = append(out[ph], ev)
		}
	}
	return out
}

func TestTriageLeftoverOfEveryGateRunIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	// Run 1 (the task gate) fails on TestA; the re-run fails on TestB, so the runs disagree
	// and a third run decides; it fails on TestA again, so the command still fails and the
	// base check runs it on the starting point. Every triage run leaves a sleep behind.
	rerun, rerun2, base := t.TempDir(), t.TempDir(), t.TempDir()
	cmd, counter := runScript(t,
		goFails("TestA"),
		loBackground(t, rerun)+"\n"+goFails("TestB"),
		loBackground(t, rerun2)+"\n"+goFails("TestA"),
		loBackground(t, base)+"\n"+goFails("TestA"),
	)
	e := loSetup(t, cmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { checkBase(c); oneAttempt(c) })
	e.task(t, "tgl")
	e.run(t, "tgl")
	assertRuns(t, e, "tgl", counter, 4)
	for _, dir := range []string{rerun, rerun2, base} {
		loAssertGone(t, loPid(t, dir))
	}
	phases := tglPhases(t, e, "tgl")
	for _, label := range []string{"triage rerun", "triage rerun 2", "triage base"} {
		line := "tgl " + label + ": killed 1 leftover process(es) started by the gate: sleep"
		if !strings.Contains(e.out.String(), line) {
			t.Errorf("log lacks %q:\n%s", line, e.out)
		}
		evs := phases[label]
		if len(evs) != 1 || evs[0]["role"] != "gate" || evs[0]["cmd"] != cmd {
			t.Errorf("leftover_killed events of %s = %v, want one for the gate command", label, evs)
			continue
		}
		if cmds, _ := evs[0]["commands"].([]any); len(cmds) != 1 || cmds[0] != "sleep" {
			t.Errorf("%s event commands = %v, want [sleep]", label, evs[0]["commands"])
		}
	}
	if len(phases) != 3 {
		t.Errorf("leftover_killed phases = %v, want the three triage runs", phases)
	}
}

func TestTriageLeftoverRecordFailureOnlyWarns(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	if err := e.p.Store.Close(); err != nil {
		t.Fatal(err)
	}
	g := gate.Result{Commands: []gate.CmdResult{
		{Cmd: "one", Exit: 1, Leftover: []string{"sleep"}},
		{Cmd: "two", Exit: 0},
		{Cmd: "three", Exit: 1, Leftover: []string{"sleep", "sh"}},
	}}
	e.p.logGateRunLeftovers(context.Background(), "tgl-warn", "triage rerun", g)
	out := e.out.String()
	for _, line := range []string{
		"tgl-warn triage rerun: killed 1 leftover process(es) started by the gate: sleep\n",
		"tgl-warn triage rerun: killed 2 leftover process(es) started by the gate: sleep, sh\n",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("log lacks %q:\n%s", line, out)
		}
	}
	if n := strings.Count(out, "tgl-warn triage rerun: warning: could not record the killed leftover processes: "); n != 2 {
		t.Errorf("%d recording warnings, want 2:\n%s", n, out)
	}
	if strings.Count(out, "started by the gate") != 2 {
		t.Errorf("a command without leftovers was logged:\n%s", out)
	}
}
