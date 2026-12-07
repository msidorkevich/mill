package keeper

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// fixNothingEvents are the data of the events of g1/a of the given kind.
func fixNothingEvents(t *testing.T, e *ciFixEnv, kind string) []map[string]any {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != kind {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestFixNothingLeavesTaskPublished(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		check  string
		script runner.Script
	}{
		"verified": {"true", runner.Script{
			runner.RoleImplementer: {implStep(nil)},
			runner.RoleVerifier:    {verdictStep("pass")},
		}},
		"gate fails": {"false", runner.Script{
			runner.RoleImplementer: {implStep(nil)},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := ciFixSetup(t, tc.check, tc.script, true)
			e.o.Cfg.MaxAttempts = 1
			e.o.Pipeline.Cfg.MaxAttempts = 1
			e.ciFixScript(t, "failure", ciFixChecks...)
			pub := e.ciFixPublished(t)

			res := e.pass(t)
			if len(res.Blocked) != 0 || len(res.Fixed) != 0 || len(res.Republished) != 0 {
				t.Fatalf("result = %+v, want nothing blocked, fixed or republished\n%s", res, e.out)
			}
			if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
				t.Fatalf("status = %s (%s), want published\n%s", tk.Status, tk.Reason, e.out)
			}
			if got := e.ciFixPublished(t); got != pub {
				t.Fatalf("published head = %s, want %s", got, pub)
			}
			started, nothing := fixNothingEvents(t, e, CIFixStartedEvent), fixNothingEvents(t, e, CIFixNothingEvent)
			if len(nothing) != 1 || len(started) != 1 || nothing[0]["seq"] != started[0]["seq"] || nothing[0]["sha"] != pub {
				t.Fatalf("started = %v, nothing = %v; want one ci-fix-nothing for the same seq at %s", started, nothing, pub)
			}
			if want := taskID + ": CI fixer found nothing to change; left published"; !strings.Contains(e.out.String(), want) {
				t.Fatalf("output lacks %q:\n%s", want, e.out)
			}
		})
	}
}
