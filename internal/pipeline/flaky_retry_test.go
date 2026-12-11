package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestFlakyRetryIsPendingUntilANewAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	type ev struct {
		kind string
		data map[string]any
	}
	blocked := ev{"gate-flaky-blocked", map[string]any{"attempt": 1}}
	gate := func(kv ...string) ev {
		d := map[string]any{"attempt": 1, "head": "x", "result": map[string]any{}}
		for _, k := range kv {
			d[k] = true
		}
		return ev{"task-gate", d}
	}
	for name, tc := range map[string]struct {
		evs  []ev
		want bool
	}{
		"never blocked":   {[]ev{gate()}, false},
		"blocked":         {[]ev{gate(), blocked}, true},
		"resolved move":   {[]ev{blocked, {"task-restacked", nil}, gate("rebase"), {"task-verdict", map[string]any{"attempt": 2}}, {"task-rebased", nil}, {"task-status", map[string]any{"status": store.TaskRunning}}}, true},
		"other phases":    {[]ev{blocked, gate("publish"), gate("keeper"), gate("sync")}, true},
		"gate without n":  {[]ev{blocked, {"task-gate", map[string]any{"rebase": true}}}, true},
		"gate":            {[]ev{blocked, gate()}, false},
		"gate, then move": {[]ev{blocked, gate(), gate("rebase")}, false},
		"reused gate":     {[]ev{blocked, gate("reused")}, false},
		"findings":        {[]ev{blocked, {"attempt-findings", map[string]any{"attempt": 2}}}, false},
		"owns":            {[]ev{blocked, {"owns-outside", map[string]any{"attempt": 2}}}, false},
		"stacked":         {[]ev{blocked, {StackedEvent, map[string]any{"attempt": 2}}}, false},
		"blocked again":   {[]ev{blocked, gate(), blocked}, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", nil, nil)
			e.task(t, "one")
			for _, v := range tc.evs {
				if _, err := e.p.Store.AppendEvent(ctx, v.kind, "", "one", v.data); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := FlakyBlockPending(ctx, e.p.Store, "one"); err != nil || got != tc.want {
				t.Errorf("pending = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

func TestFlakyRetryGivesTheImplementerTheFindingsAndAllItsAttempts(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t)
	real := filepath.Join(t.TempDir(), "real")
	e := setup(t, cmd, flakyBlockScript(4), nil)
	e.task(t, "one", "[ ! -f '"+real+"' ] || { echo \"--- FAIL: TestReal$(grep -c hello hello.txt) (0.00s)\"; exit 1; }")
	if out := e.run(t, "one"); out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	// The gate really fails from now on, naming another test for each change.
	if err := os.WriteFile(real, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.p.Cfg.MaxAttempts = 2
	out := e.run(t, "one")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want blocked after two implementer attempts\n%s", out, e.out)
	}
	if !strings.Contains(e.out.String(), "without the implementer after a flaky gate") {
		t.Errorf("the gate-only attempt is not logged:\n%s", e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 3 || !strings.Contains(ps[1], "TestReal1") {
		t.Errorf("%d implementer prompts, want 3, the second with the gate's finding", len(ps))
	}
}
