package doctor

import (
	"strings"
	"testing"
)

func TestRestackGateCIWithoutStatusHookWarnsOfLocalFallback(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "restack_gate = \"ci\"\n", "exit 0"))
	c, ok := byName(r)["restack_gate"]
	if !ok || c.Status != Warn {
		t.Fatalf("report = %+v, want a restack_gate warning", r)
	}
	if !r.OK {
		t.Fatalf("report = %+v, want OK: the restack_gate check only warns", r)
	}
	for _, want := range []string{"falls back to \"local\"", "status ="} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q lacks %q", c.Detail, want)
		}
	}
}

func TestRestackGateCIWithStatusHookDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "restack_gate = \"ci\"\nstatus = \"./hooks/hook.sh\"\n", "exit 0"))
	if _, ok := byName(r)["restack_gate"]; ok {
		t.Fatalf("report = %+v, want no restack_gate check", r)
	}
}

func TestRestackGateLocalDoesNotWarn(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "restack_gate = \"local\"\n", "exit 0"))
	if _, ok := byName(r)["restack_gate"]; ok {
		t.Fatalf("report = %+v, want no restack_gate check", r)
	}
}
