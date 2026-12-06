package cli

import (
	"strings"
	"testing"
)

const hookEnvWant = "mill %s: hook_env names MILL_TEST_TOKEN, which is not set in this shell; export MILL_TEST_TOKEN=... before running mill, or remove it from hook_env in .mill/config.toml\n"

func hookEnvRepo(t *testing.T, extra string) string {
	t.Helper()
	return goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), extra+"hook_env = [\"MILL_TEST_TOKEN\"]\n")
}

func hookEnvRun(t *testing.T, root string, vars map[string]string, args ...string) result {
	t.Helper()
	return runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Getenv: fakeGetenv(vars)}, args...)
}

func TestHookEnvPreflightRefusesRunSyncAndKeepWhenVariableUnset(t *testing.T) {
	t.Parallel()
	root := hookEnvRepo(t, "on_publish = \"true\"\n")
	for _, cmd := range []string{"run", "sync", "keep"} {
		args := []string{cmd}
		if cmd == "run" {
			args = append(args, "g1")
		}
		r := hookEnvRun(t, root, map[string]string{"MILL_TEST_TOKEN": ""}, args...)
		if r.code != ExitError {
			t.Errorf("%s: code %d, want %d: %+v", cmd, r.code, ExitError, r)
		}
		if want := strings.Replace(hookEnvWant, "%s", cmd, 1); r.stderr != want {
			t.Errorf("%s: stderr %q, want %q", cmd, r.stderr, want)
		}
		if r.stdout != "" {
			t.Errorf("%s: did work before refusing: %q", cmd, r.stdout)
		}
	}
}

func TestHookEnvPreflightPassesWithoutHookConfigured(t *testing.T) {
	t.Parallel()
	root := hookEnvRepo(t, "")
	r := hookEnvRun(t, root, nil, "run", "g1")
	if r.code != ExitOK || strings.Contains(r.stderr, "hook_env") {
		t.Fatalf("run: %+v", r)
	}
}

func TestHookEnvPreflightProceedsWhenVariableSet(t *testing.T) {
	t.Parallel()
	root := hookEnvRepo(t, "on_publish = \"true\"\n")
	vars := map[string]string{"MILL_TEST_TOKEN": "x"}
	if r := hookEnvRun(t, root, vars, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	for _, cmd := range []string{"sync", "keep"} {
		if r := hookEnvRun(t, root, vars, cmd); strings.Contains(r.stderr, "hook_env") {
			t.Errorf("%s refused with every variable set: %+v", cmd, r)
		}
	}
}
