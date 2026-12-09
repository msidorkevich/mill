package doctor

import (
	"strings"
	"testing"
)

func TestOnEventUnsetIsSkipped(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "", "exit 1"))
	if c := byName(r)["on_event"]; !r.OK || c.Status != Skip {
		t.Fatalf("report = %+v, want OK with on_event skipped", r)
	}
}

func TestOnEventRunsInCheckMode(t *testing.T) {
	t.Parallel()
	// The hook passes only when doctor runs it in check mode.
	script := `[ "$MILL_HOOK_CHECK" = 1 ] || { echo "not in check mode" >&2; exit 1; }
[ "$MILL_HOOK_EVENT" = event ] || { echo "event $MILL_HOOK_EVENT" >&2; exit 1; }
exit 0`
	r := runHookDoctor(hookRepo(t, "on_event = \"./hooks/hook.sh\"\n", script))
	if c := byName(r)["on_event"]; !r.OK || c.Status != OK {
		t.Fatalf("on_event = %+v (report %+v), want ok", c, r)
	}
}

func TestFailingOnEventFailsDoctor(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "on_event = \"./hooks/hook.sh\"\n", "echo jq not found >&2\nexit 1"))
	c := byName(r)["on_event"]
	if r.OK || c.Status != Fail {
		t.Fatalf("on_event = %+v, want a failing check failing doctor", c)
	}
	for _, want := range []string{"hook on_event", "exit 1", "jq not found"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q lacks %q", c.Detail, want)
		}
	}
}

func TestOnEventMissingProgramFails(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "on_event = \"./hooks/missing.sh\"\n", "exit 0"))
	c := byName(r)["on_event"]
	if r.OK || c.Status != Fail || !strings.Contains(c.Detail, "not found") {
		t.Fatalf("on_event = %+v, want a failure naming the missing program", c)
	}
}
