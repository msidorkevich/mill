package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// reachAfter returns an Env.Reach that fails the first fails calls and then succeeds, and the
// number of calls made.
func reachAfter(fails int32) (func(context.Context) error, *atomic.Int32) {
	var n atomic.Int32
	return func(context.Context) error {
		if n.Add(1) <= fails {
			return errors.New("the API api.anthropic.com:443 cannot be reached: test")
		}
		return nil
	}, &n
}

func unreachableRun(t *testing.T, root string, reach func(context.Context) error) result {
	t.Helper()
	return runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Reach: reach,
		Getenv: func(k string) string {
			if k == store.OpOriginEnv {
				return store.OpOriginAuto
			}
			return os.Getenv(k)
		}}, "run", "g2")
}

func TestRunUnreachablePublishLeavesTaskApprovedAndPublishesWhenReachable(t *testing.T) {
	t.Parallel()
	root, bare := autoPublishRepo(t, `publish = "auto"`, true)
	// The origin is reached over a fake ssh whose first git-receive-pack finds the connection
	// closed; every later call runs the command on the bare remote.
	dir := t.TempDir()
	marker := filepath.Join(dir, "closed-once")
	ssh := filepath.Join(dir, "ssh")
	body := "#!/bin/sh\nfor last; do :; done\n" +
		"case \"$last\" in git-receive-pack*) if [ ! -f '" + marker + "' ]; then : > '" + marker +
		"'; echo 'Connection closed by 192.0.2.1 port 22' >&2; exit 255; fi;; esac\n" +
		"exec sh -c \"$last\"\n"
	testenv.WriteExecutable(t, ssh, []byte(body))
	gitC(t, root, "config", "core.sshCommand", ssh)
	gitC(t, root, "remote", "set-url", "origin", "ssh://localhost"+bare)
	reach, calls := reachAfter(1)
	r := unreachableRun(t, root, reach)
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if calls.Load() < 2 {
		t.Errorf("Env.Reach was called %d times, want it to fail once and then succeed", calls.Load())
	}
	s := openTestStore(t, root)
	a, err := s.GetTask(context.Background(), "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the first push did not fail with a closed connection: %v", err)
	}
	if a.Status != store.TaskPublished {
		t.Fatalf("g2/a = %s (%s), want published by the same run\n%s", a.Status, a.Reason, r.stdout)
	}
	if !strings.Contains(r.stdout, "published g2/a as review/g2/a") {
		t.Errorf("output does not report the publish:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "unreachable") || !strings.Contains(r.stdout, "reachable again") {
		t.Errorf("output lacks the hold and resume lines:\n%s", r.stdout)
	}
}

func TestRunUnreachableImplementerResumesWithoutRetryBlocked(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {
  "g2/a": {"implementer": [{"error": "API Error: Can't reach the API server (ENOTFOUND)", "unreachable": true},
                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `
}}`
	root := goalRepo(t, script, "")
	for _, args := range [][]string{{"plan", "--file", writePlan(t, chainPlan)}, {"plan", "approve", "g2"}} {
		if r := run(t, root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	reach, calls := reachAfter(1)
	r := unreachableRun(t, root, reach)
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if calls.Load() < 2 {
		t.Errorf("Env.Reach was called %d times, want it to fail once and then succeed", calls.Load())
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g2/a", "g2/b"} {
		tk, err := s.GetTask(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskVerified {
			t.Errorf("%s = %s (%s), want verified\n%s", id, tk.Status, tk.Reason, r.stdout)
		}
	}
	if !strings.Contains(r.stdout, "unreachable") || !strings.Contains(r.stdout, "reachable again") {
		t.Errorf("output lacks the hold and resume lines:\n%s", r.stdout)
	}
}
