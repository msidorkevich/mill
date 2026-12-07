package doctor

import (
	"testing"
)

// hookWarnText is the warning the fake hook prints in check mode.
const hookWarnText = "fake hook: warning: the token cannot set commit statuses"

func TestDoctorWarnsWhenHookCheckPrintsWarning(t *testing.T) {
	t.Parallel()
	script := `[ "$MILL_HOOK_CHECK" = 1 ] || exit 1
echo '` + hookWarnText + `' >&2
exit 0`
	r := runHookDoctor(hookRepo(t, "on_publish = \"./hooks/hook.sh\"\n", script))
	c := byName(r)["on_publish"]
	want := `"./hooks/hook.sh" passed in check mode with warnings: ` + hookWarnText
	if !r.OK || c.Status != Warn || c.Detail != want {
		t.Fatalf("check = %+v, report OK = %v; want warn %q with OK report", c, r.OK, want)
	}
}

func TestDoctorHookCheckWithoutWarningIsOK(t *testing.T) {
	t.Parallel()
	r := runHookDoctor(hookRepo(t, "on_publish = \"./hooks/hook.sh\"\n", "echo all good\nexit 0"))
	c := byName(r)["on_publish"]
	want := `"./hooks/hook.sh" passed in check mode`
	if !r.OK || c.Status != OK || c.Detail != want {
		t.Fatalf("check = %+v, report OK = %v; want ok %q", c, r.OK, want)
	}
}
