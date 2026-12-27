package hook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestBaseStatusDocumentHasNoTask(t *testing.T) {
	t.Parallel()
	cfg := hookConfig(t)
	d := BaseStatusDocument(cfg, t.TempDir(), probeSHA)
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]any{
		"schema": Schema, "event": "base-status", "base_branch": cfg.BaseBranch,
		"repo_base_branch": cfg.BaseBranch, "head_sha": probeSHA, "task_id": "", "title": "",
	} {
		if m[k] != v {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
}

func TestBaseStatusRunsStatusHookWithEventAndDocument(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = "cat > '" + f.path("stdin") + "'; printf %s \"$MILL_HOOK_EVENT\" > '" + f.path("event") + "'; " +
		"echo '{\"schema\":\"mill/status@1\",\"state\":\"failure\",\"url\":\"\",\"checks\":[{\"name\":\"unit\",\"state\":\"failure\",\"summary\":\"boom\"}]}'"
	st, err := BaseStatus(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA)
	if err != nil {
		t.Fatal(err)
	}
	if st.State != "failure" || len(st.Checks) != 1 || st.Checks[0].Name != "unit" || st.Checks[0].State != "failure" {
		t.Errorf("status = %+v, want failure with check unit", st)
	}
	if got := read(t, f.path("event")); got != "base-status" {
		t.Errorf("MILL_HOOK_EVENT = %q, want base-status", got)
	}
	var d Document
	if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &d); err != nil {
		t.Fatal(err)
	}
	if d.Event != EventBaseStatus || d.HeadSHA != probeSHA || d.BaseBranch != cfg.BaseBranch || d.TaskID != "" || d.RemoteURL == "" {
		t.Errorf("hook stdin = %+v, want the base-status document", d)
	}
}

func TestBaseStatusFailsWhenHookFailsIsSilentOrUnparsable(t *testing.T) {
	t.Parallel()
	for name, script := range map[string]string{
		"exit":     "echo nope >&2; exit 3",
		"silent":   "exit 0",
		"garbage":  "echo '{not json'",
		"badstate": "echo '{\"schema\":\"mill/status@1\",\"state\":\"great\"}'",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			probeRepo(t, f)
			cfg := hookConfig(t)
			cfg.Status = script
			st, err := BaseStatus(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA)
			if err == nil {
				t.Fatalf("BaseStatus = %+v, want an error", st)
			}
			if !strings.Contains(err.Error(), "status hook (base-status)") || !strings.Contains(err.Error(), "fix the hook") {
				t.Errorf("error %q must name the hook and the next step", err)
			}
		})
	}
}

func TestBaseStatusFailsWithoutStatusHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.Status = ""
	if _, err := BaseStatus(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA); err == nil || !strings.Contains(err.Error(), "hooks.status") {
		t.Errorf("error = %v, want one naming hooks.status", err)
	}
}
