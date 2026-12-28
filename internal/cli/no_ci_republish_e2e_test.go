//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/testenv"
)

// This test covers a published PR on which the forge never started CI: after ci_start_grace
// `mill needs` lists it with `mill task republish`, republishing moves the remote ref, and once
// the status hook reports CI for the new commit the item is replaced by the CI-running wait.

const (
	ncreTask   = "g1/a"
	ncreBranch = "refs/heads/review/g1/a"
)

// ncreRun runs mill in root with the injected clock at now and millisecond polls and waits.
func ncreRun(t *testing.T, root string, now time.Time, args ...string) result {
	t.Helper()
	wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	r := runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now: func() time.Time { return now }, KeepWait: wait, MergeWait: wait}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// ncreHook is the fake status hook: it reports "none" for every head sha without a file named
// after it in dir, and the file's JSON for one with a file.
type ncreHook struct{ dir string }

// ncreSetup publishes g1/a to a bare remote with publish = auto and the status hook configured
// with millisecond intervals.
func ncreSetup(t *testing.T, start time.Time) (root, bare string, h *ncreHook) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{ncreTask: "a.txt"}), "")
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `publish = "manual"`, `publish = "auto"`, 1)
	h = &ncreHook{dir: t.TempDir()}
	none, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "none", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	script := `in=$(cat); case "$in" in *'"event":"ready"'*) exit 0;; esac
sha=$(printf '%s' "$in" | sed -n 's/.*"head_sha":"\([^"]*\)".*/\1/p')
f='` + h.dir + `'/$sha.json
if [ -f "$f" ]; then cat "$f"; else printf '%s\n' '` + string(none) + `'; fi
`
	sh := filepath.Join(h.dir, "status.sh")
	testenv.WriteExecutable(t, sh, []byte(script))
	top := "status = \"sh " + sh + "\"\nstatus_interval = \"1ms\"\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(top+cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "No CI", schedTask{id: "a", file: "a.txt"}))
	bare = addRemote(t, root)
	ncreRun(t, root, start, "run", "g1")
	return root, bare, h
}

// ncreReport makes the hook report state for head sha.
func (h *ncreHook) ncreReport(t *testing.T, sha, state string) {
	t.Helper()
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, sha+".json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestNoCIRunIsReportedAndRepublishStartsCI(t *testing.T) {
	t.Parallel()
	// The store stamps the push with the wall clock, so the injected clock starts there and then
	// jumps an hour ahead: far past ci_start_grace, whatever the speed of the machine.
	start := time.Now()
	root, bare, h := ncreSetup(t, start)
	s := openTestStore(t, root)
	old := ciPollPublishedSHA(t, s, ncreTask)
	if got := remoteRefs(t, bare)[ncreBranch]; got != old {
		t.Fatalf("review branch = %s, want the published commit %s", got, old)
	}

	// The hook has answered "none" for the pushed commit; the grace (default 10m) passes.
	late := start.Add(time.Hour)
	ncreRun(t, root, late, "keep", "g1")
	var needs string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("mill needs last printed:\n%s", needs)
		}
	})
	testenv.Eventually(t, "mill needs to list the no-CI item", func() bool {
		needs = ncreRun(t, root, late, "needs").stdout
		return strings.Contains(needs, "no CI run since the push at "+old[:8])
	})
	if !strings.Contains(needs, "mill task republish "+ncreTask) {
		t.Errorf("needs lacks the republish command:\n%s", needs)
	}
	// Before the grace is over the item is not shown.
	if early := ncreRun(t, root, start.Add(-time.Minute), "needs").stdout; strings.Contains(early, "no CI run since") {
		t.Errorf("needs shows the no-CI item inside the grace:\n%s", early)
	}

	if r := ncreRun(t, root, late, "task", "republish", ncreTask); !strings.Contains(r.stdout, "pushed again") {
		t.Errorf("republish stdout lacks the pushed-again line:\n%s", r.stdout)
	}
	fresh := remoteRefs(t, bare)[ncreBranch]
	if fresh == "" || fresh == old {
		t.Fatalf("review branch = %q, want a new commit after %s", fresh, old)
	}

	// CI now reports for the new commit only.
	h.ncreReport(t, fresh, "pending")
	ncreRun(t, root, late, "keep", "g1")
	testenv.Eventually(t, "mill needs to show CI running at the new commit", func() bool {
		needs = ncreRun(t, root, late, "needs").stdout
		return strings.Contains(needs, "waiting: CI running at "+fresh[:8])
	})
	if strings.Contains(needs, "no CI run since") {
		t.Errorf("needs still shows the no-CI item:\n%s", needs)
	}
	if got := ciPollPublishedSHA(t, s, ncreTask); got != fresh {
		t.Errorf("published sha = %s, want %s", got, fresh)
	}
}
