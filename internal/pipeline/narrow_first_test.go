package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestCheckCmdSkippedWhenATaskCheckFails(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	checkCmd := "touch '" + ran + "'"
	e := setup(t, checkCmd, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, func(c *config.Config) { c.GateRerun, c.MaxAttempts = true, 1 })
	e.task(t, "skips", "test -f missing.txt")
	out := e.run(t, "skips")
	if out.Status == store.TaskVerified {
		t.Fatalf("outcome = %+v, want a failed attempt\n%s", out, e.out)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("check_cmd ran (err %v)", err)
	}
	gates := e.events(t, "skips", "task-gate")
	if len(gates) != 1 {
		t.Fatalf("task-gate events = %v", gates)
	}
	res, _ := gates[0]["result"].(map[string]any)
	cmds, _ := res["commands"].([]any)
	if res["passed"] != false || len(cmds) != 2 {
		t.Fatalf("gate result = %v", res)
	}
	c, _ := cmds[0].(map[string]any)
	if c["cmd"] != checkCmd || c["skipped"] != true || c["exit"] != float64(-1) {
		t.Fatalf("check_cmd result = %v", c)
	}
	f, err := LastFindings(context.Background(), e.p.Store, "skips")
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 1 || !strings.Contains(f[0].Issue, "`test -f missing.txt` failed") || strings.Contains(f[0].Issue, ran) {
		t.Fatalf("findings = %+v, want only the task check", f)
	}
	if !strings.Contains(e.out.String(), "skipped: "+checkCmd) {
		t.Fatalf("the log does not name the skipped check_cmd:\n%s", e.out)
	}
	if len(e.events(t, "skips", "gate-flaky")) != 0 {
		t.Fatal("a skipped command was reported as flaky")
	}
}

func TestTaskChecksRunBeforeCheckCmd(t *testing.T) {
	t.Parallel()
	order := filepath.Join(t.TempDir(), "order")
	e := setup(t, "echo check_cmd >> '"+order+"'", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.task(t, "ordered", "echo check >> '"+order+"'")
	out := e.run(t, "ordered")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	b, err := os.ReadFile(order)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "check\ncheck_cmd\n" {
		t.Fatalf("run order = %q, want the task check first", b)
	}
	// Each command keeps its log number by its position: check_cmd first.
	for i, want := range []string{"check_cmd", "check"} {
		log := filepath.Join(e.p.Paths.Runs, "ordered", "a1", "gate-"+strconv.Itoa(i+1)+".log")
		if _, err := os.Stat(log); err != nil {
			t.Fatalf("log of %s: %v", want, err)
		}
	}
}

func TestTaskChecksRunBeforeCheckCmdWhichDecidesTheGate(t *testing.T) {
	t.Parallel()
	e := setup(t, "echo red; exit 1", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
	}, func(c *config.Config) { c.MaxAttempts = 1 })
	e.task(t, "red", "test -f hello.txt")
	out := e.run(t, "red")
	if out.Status == store.TaskVerified {
		t.Fatalf("outcome = %+v, want a failed attempt", out)
	}
	f, err := LastFindings(context.Background(), e.p.Store, "red")
	if err != nil {
		t.Fatal(err)
	}
	if len(f) != 1 || !strings.Contains(f[0].Issue, "`echo red; exit 1` failed (exit 1)") {
		t.Fatalf("findings = %+v, want check_cmd", f)
	}
}

func TestCheckCmdSkippedRunsAfterAFlakyTaskCheckInTheSameGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		exit    string
		blocked bool // on the flaky check
	}{
		{name: "passes", exit: "0", blocked: true},
		{name: "fails", exit: "1", blocked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ran := filepath.Join(dir, "ran")
			checkCmd := "touch '" + ran + "'; exit " + tc.exit
			check := flakyCmd(filepath.Join(dir, "count"))
			e := setup(t, checkCmd, runner.Script{
				runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
				runner.RoleVerifier:    {verdict("pass")},
			}, func(c *config.Config) { c.GateRerun, c.MaxAttempts = true, 1 })
			e.task(t, "flaky", check)
			out := e.run(t, "flaky")
			if out.Status != store.TaskBlocked || strings.HasPrefix(out.Reason, "flaky ") != tc.blocked {
				t.Fatalf("outcome = %+v, want blocked on the flaky check=%v\n%s", out, tc.blocked, e.out)
			}
			if _, err := os.Stat(ran); err != nil {
				t.Fatalf("check_cmd never ran: %v", err)
			}
			if n := len(e.events(t, "flaky", "task-gate")); n != 1 {
				t.Fatalf("%d task-gate events, want 1 (one gate)", n)
			}
			evs := e.events(t, "flaky", "gate-flaky")
			if len(evs) != 1 {
				t.Fatalf("gate-flaky events = %v", evs)
			}
			if cmds, _ := evs[0]["commands"].([]any); len(cmds) != 1 || cmds[0] != check {
				t.Fatalf("gate-flaky commands = %v, want only the task check", evs[0]["commands"])
			}
			if tc.blocked {
				return
			}
			f, err := LastFindings(context.Background(), e.p.Store, "flaky")
			if err != nil {
				t.Fatal(err)
			}
			if len(f) != 1 || !strings.Contains(f[0].Issue, "`"+checkCmd+"` failed (exit 1)") {
				t.Fatalf("findings = %+v, want check_cmd", f)
			}
			if n := e.gateResultRows(t); n != 0 {
				t.Fatalf("%d gate_results rows, want 0", n)
			}
		})
	}
}
