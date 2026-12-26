package doctor

import (
	"context"
	"strings"
	"testing"
)

const hookEnvCfg = "on_publish = \"./hooks/hook.sh\"\nhook_env = [\"MILL_DOCTOR_TOKEN\", \"MILL_DOCTOR_HOST\"]\n"

func runHookEnvDoctor(t *testing.T, cfgText string, env map[string]string) Report {
	t.Helper()
	return Run(context.Background(), fakeEnv{tools: goodTools, getenv: env}.opts(hookRepo(t, cfgText, "exit 0")))
}

func TestDoctorHookEnvFailsNamingEveryUnsetVariable(t *testing.T) {
	t.Parallel()
	r := runHookEnvDoctor(t, hookEnvCfg, map[string]string{"MILL_DOCTOR_HOST": "example"})
	c := byName(r)["hook_env"]
	if r.OK || c.Status != Fail {
		t.Fatalf("check = %+v, report OK = %v; want a failed hook_env check", c, r.OK)
	}
	if !strings.Contains(c.Detail, "MILL_DOCTOR_TOKEN") || strings.Contains(c.Detail, "MILL_DOCTOR_HOST") {
		t.Errorf("detail %q should name only MILL_DOCTOR_TOKEN", c.Detail)
	}
	for _, want := range []string{"not set in this shell", "restart mill tui", "remove it from hook_env"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q lacks %q", c.Detail, want)
		}
	}
}

func TestDoctorHookEnvFailureListsAllUnsetVariables(t *testing.T) {
	t.Parallel()
	r := runHookEnvDoctor(t, hookEnvCfg, nil)
	c := byName(r)["hook_env"]
	if c.Status != Fail || !strings.Contains(c.Detail, "MILL_DOCTOR_TOKEN, MILL_DOCTOR_HOST") {
		t.Fatalf("check = %+v, want a failure naming both variables in order", c)
	}
}

func TestDoctorHookEnvOKWhenAllSet(t *testing.T) {
	t.Parallel()
	r := runHookEnvDoctor(t, hookEnvCfg, map[string]string{"MILL_DOCTOR_TOKEN": "t", "MILL_DOCTOR_HOST": "h"})
	c := byName(r)["hook_env"]
	if !r.OK || c.Status != OK || c.Detail != "hook_env: 2 variable(s) set" {
		t.Fatalf("check = %+v, report OK = %v; want ok with 2 variables set", c, r.OK)
	}
}

func TestDoctorHookEnvOKWhenEmpty(t *testing.T) {
	t.Parallel()
	r := runHookEnvDoctor(t, "on_publish = \"./hooks/hook.sh\"\n", nil)
	c := byName(r)["hook_env"]
	if !r.OK || c.Status != OK || c.Detail != "hook_env is empty" {
		t.Fatalf("check = %+v, report OK = %v; want ok saying hook_env is empty", c, r.OK)
	}
}

func TestDoctorHookEnvSkippedWhenConfigFails(t *testing.T) {
	t.Parallel()
	dir := gitRepo(t)
	initRepo(t, dir, "check_cmd = \"true\"\nhook_env = 1\n")
	r := Run(context.Background(), fakeEnv{tools: goodTools}.opts(dir))
	c := byName(r)
	if c["config"].Status != Fail || c["hook_env"].Status != Skip {
		t.Fatalf("config = %+v, hook_env = %+v; want config fail and hook_env skip", c["config"], c["hook_env"])
	}
}
