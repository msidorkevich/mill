package hook

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
)

const probeSHA = "0123456789abcdef0123456789abcdef01234567"

// probeRepo makes the fixture's root a git repo with an origin remote.
func probeRepo(t *testing.T, f *fixture) {
	t.Helper()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "git@github.com:acme/widgets.git"}} {
		if _, err := gitx.Run(context.Background(), f.root, args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestStatusProbeDocumentHasNoTask(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	d, err := BuildStatusProbe(context.Background(), cfg, f.root, "g1", "mill/g1/ci-probe", probeSHA)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		"schema": Schema, "event": EventStatus, "goal_id": "g1", "task_id": "", "ci_probe": true,
		"review_branch": "mill/g1/ci-probe", "head_sha": probeSHA, "base_branch": cfg.BaseBranch,
		"remote": cfg.Remote, "remote_url": "git@github.com:acme/widgets.git",
	}
	for k, v := range want {
		if !reflect.DeepEqual(m[k], v) {
			t.Errorf("%s = %#v, want %#v", k, m[k], v)
		}
	}
}

func TestStatusProbeRunsStatusHookWithProbeDocument(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = "cat > '" + f.path("stdin") + "'; echo '{\"schema\":\"mill/status@1\",\"state\":\"pending\",\"url\":\"\",\"checks\":[{\"name\":\"ci\",\"state\":\"pending\"}]}'"
	st, err := RunStatusProbe(context.Background(), f.runner(cfg, time.Millisecond), "g1", "mill/g1/ci-probe", probeSHA)
	if err != nil {
		t.Fatal(err)
	}
	want := Status{Schema: StatusSchema, State: "pending", Checks: []StatusCheck{{Name: "ci", State: "pending"}}}
	if !reflect.DeepEqual(st, want) {
		t.Errorf("status = %+v, want %+v", st, want)
	}
	var d Document
	if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &d); err != nil {
		t.Fatal(err)
	}
	if !d.CIProbe || d.TaskID != "" || d.ReviewBranch != "mill/g1/ci-probe" || d.HeadSHA != probeSHA {
		t.Errorf("hook stdin = %+v, want the CI probe document", d)
	}
}

func TestStatusProbeFailsWithoutStatusHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	_, err := RunStatusProbe(context.Background(), f.runner(hookConfig(t), time.Millisecond), "g1", "mill/g1/ci-probe", probeSHA)
	if err == nil || !strings.Contains(err.Error(), "hooks.status") {
		t.Fatalf("err = %v, want one naming hooks.status", err)
	}
}

func TestStatusProbeFailsOnInvalidStatus(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = `echo '{"schema":"mill/status@1","state":"green","checks":[]}'`
	_, err := RunStatusProbe(context.Background(), f.runner(cfg, time.Millisecond), "g1", "mill/g1/ci-probe", probeSHA)
	if err == nil || !strings.Contains(err.Error(), "mill/status@1") {
		t.Fatalf("err = %v, want an invalid status error", err)
	}
}
