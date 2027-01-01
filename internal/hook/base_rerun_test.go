package hook

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"
)

// brrRecordingHook is a status hook that records its event and stdin in the fixture directory
// and prints a status on stdout, which BaseRerun must ignore.
func brrRecordingHook(f *fixture) string {
	return "printf %s \"$MILL_HOOK_EVENT\" > '" + f.path("event") + "'; cat > '" + f.path("stdin") + "'; echo ignored-stdout"
}

func TestBaseRerunSendsRerunDocumentToStatusHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = brrRecordingHook(f)
	if err := BaseRerun(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA); err != nil {
		t.Fatal(err)
	}
	if got := read(t, f.path("event")); got != "rerun" {
		t.Errorf("MILL_HOOK_EVENT = %q, want rerun", got)
	}
	var d Document
	if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &d); err != nil {
		t.Fatal(err)
	}
	if d.Schema != Schema || d.Event != EventRerun || d.HeadSHA != probeSHA || d.BaseBranch != cfg.BaseBranch ||
		d.RemoteURL == "" || d.ReviewBranch != "" || d.TaskID != "" {
		t.Errorf("hook stdin = %+v, want a rerun document for the base branch with a remote URL and no review branch or task", d)
	}
}

func TestBaseRerunSucceedsWhenHookExitsZeroSilently(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = "exit 0"
	if err := BaseRerun(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA); err != nil {
		t.Errorf("BaseRerun = %v, want nil", err)
	}
}

func TestBaseRerunFailsWhenHookExitsNonZero(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = "echo brr-no-such-workflow >&2; exit 3"
	err := BaseRerun(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA)
	if err == nil {
		t.Fatal("BaseRerun = nil, want an error")
	}
	for _, want := range []string{"status hook (rerun)", "exit 3", "brr-no-such-workflow", "fix the hook"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must contain %q", err, want)
		}
	}
}

func TestBaseRerunFailsWhenHookTimesOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = "sleep 600"
	r := f.runner(cfg, time.Millisecond)
	expired := make(chan time.Time)
	close(expired)
	r.After = func(time.Duration) <-chan time.Time { return expired }
	err := BaseRerun(context.Background(), r, cfg, f.root, probeSHA)
	if err == nil {
		t.Fatal("BaseRerun = nil, want a timeout error")
	}
	for _, want := range []string{"status hook (rerun)", "timed out", "hook_timeout"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q must contain %q", err, want)
		}
	}
}

func TestBaseRerunFailsWithoutStatusHook(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Status = ""
	err := BaseRerun(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA)
	if err == nil || !strings.Contains(err.Error(), "hooks.status") {
		t.Errorf("error = %v, want one naming hooks.status", err)
	}
}

func TestBaseRerunFailsWhenRemoteHasNoURL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	probeRepo(t, f)
	cfg := hookConfig(t)
	cfg.Remote = "brr-missing"
	cfg.Status = brrRecordingHook(f)
	err := BaseRerun(context.Background(), f.runner(cfg, time.Millisecond), cfg, f.root, probeSHA)
	if err == nil || !strings.Contains(err.Error(), "brr-missing") || !strings.Contains(err.Error(), "git remote add") {
		t.Errorf("error = %v, want one naming the remote and the next step", err)
	}
	if _, statErr := os.Stat(f.path("event")); !errors.Is(statErr, fs.ErrNotExist) {
		t.Errorf("the status hook ran without a remote URL: stat = %v", statErr)
	}
}
