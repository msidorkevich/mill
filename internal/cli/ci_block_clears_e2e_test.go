//go:build e2e

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// This test publishes a docs-only task with the fake runner and a fake forge (a status hook
// script that reads its result from files of a temp dir). CI fails on a test the change cannot
// reach, is re-run and fails again with a failure the keeper cannot place: the task is blocked
// "CI failed twice at <sha>" with a ci-green clear condition. A success recorded at another
// head does not clear the block; the hook's success at the published head does, by itself, in
// the run's keeper pass, and the task keeps its approval. Time is injected and every wait is a
// testenv wait.

// ecbStart runs `mill run` with watching and millisecond waits in a goroutine. It returns the
// run, its End (closed when cli.Run returns) and stop, which cancels the run and waits for it.
func ecbStart(t *testing.T, root string) (r *asyncRun, end testenv.End, stop func()) {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	r = startAsyncRun(func(stdout, stderr io.Writer) int {
		defer close(ended)
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
			Now:        func() time.Time { return now },
			KeepWait:   func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			MergeWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			CIPollWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			RunWatch:   true}, []string{"run", "g1"})
	})
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		r.finish(t)
	}
	t.Cleanup(stop)
	return r, testenv.End{What: "mill run returned", C: ended}, stop
}

// ecbSecondLog is the log of the failing check of the failure the re-run reports.
const ecbSecondLog = "the build broke\n"

// ecbForge replaces the status hook of the forge ciUnreachSetup made: until it is asked to
// re-run CI it reports the first failure (failure.json); then pending CI; once the test creates
// "second", the second failure, a failing check whose log names no test; once it creates
// "release", success.
func ecbForge(t *testing.T, bare, forgeDir string) {
	t.Helper()
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "failure",
		Checks: []hook.StatusCheck{{Name: "unit", State: "failure", Summary: "failed", Log: ecbSecondLog}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forgeDir, "failure2.json"), append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "pending", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(forgeDir, "pending.json"), append(p, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	q := func(name string) string { return testenv.Quote(filepath.Join(forgeDir, name)) }
	script := `in=$(cat); doc=$(printf '%s' "$in" | tr -d '\n')
case "$MILL_HOOK_EVENT" in
rerun) : > ` + q("rerun") + `; exit 0;;
pr-state) br=$(printf '%s' "$doc" | sed -n 's/.*"branch":"\([^"]*\)".*/\1/p'); st=open
  git -C ` + testenv.Quote(bare) + ` merge-base --is-ancestor "refs/heads/$br" refs/heads/main 2>/dev/null && st=merged
  printf '{"schema":"mill/pr-state@1","number":1,"state":"%s","target":"main","url":""}\n' "$st"; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
status) ;;
*) exit 0;;
esac
if [ -f ` + q("rerun") + ` ] && [ -f ` + q("release") + ` ]; then cat ` + q("success.json") + `
elif [ -f ` + q("rerun") + ` ] && [ -f ` + q("second") + ` ]; then cat ` + q("failure2.json") + `
elif [ -f ` + q("rerun") + ` ]; then cat ` + q("pending.json") + `
else cat ` + q("failure.json") + `; fi
`
	testenv.WriteExecutable(t, filepath.Join(forgeDir, "status.sh"), []byte(script))
}

// ecbCIStatuses lists the sha and state of each ci-status event of g1/a, oldest first.
func ecbCIStatuses(t *testing.T, s *store.Store) [][3]string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), cseTask)
	if err != nil {
		t.Fatal(err)
	}
	var out [][3]string
	for _, ev := range evs {
		if ev.Kind != cistatus.Event {
			continue
		}
		var d struct {
			SHA, State string
			Checks     []struct{ Log string }
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		log := ""
		if len(d.Checks) > 0 {
			log = d.Checks[0].Log
		}
		out = append(out, [3]string{d.SHA, d.State, log})
	}
	return out
}

func TestE2ECIBlockClearsWhenCIAtTheSameHeadTurnsGreen(t *testing.T) {
	t.Parallel()
	root, bare, forgeDir, s := ciUnreachSetup(t)
	ecbForge(t, bare, forgeDir)
	ctx := context.Background()
	published := ciPollPublishedSHA(t, s, cseTask)

	// CI fails on an unreachable test: the first keeper pass re-runs it. The re-run fails
	// again in a way the keeper cannot place: the next pass blocks the task.
	cseRun(t, root, "keep", "g1")
	if evs := ciUnreachEvents(t, s, "ci-rerun"); len(evs) != 1 || evs[0]["sha"] != published {
		t.Fatalf("ci-rerun events = %v, want one at %s", evs, published)
	}
	// The re-run is pending, then fails again.
	cseRun(t, root, "keep", "g1")
	if err := os.WriteFile(filepath.Join(forgeDir, "second"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cseRun(t, root, "keep", "g1")
	if st, reason := statusOf(t, s, cseTask); st != store.TaskBlocked {
		t.Fatalf("%s = %s %q after CI failed twice, want blocked", cseTask, st, reason)
	}

	tk, err := s.GetTask(ctx, cseTask)
	if err != nil {
		t.Fatal(err)
	}
	if want := "CI failed twice at " + strx.Short(published); !strings.HasPrefix(tk.Reason, want) {
		t.Errorf("block reason = %q, want it to start with %q", tk.Reason, want)
	}
	if tk.BlockClear == nil || tk.BlockClear.Kind != store.ClearCIGreen || tk.BlockClear.Ref != published {
		t.Fatalf("block clear = %+v, want %s at %s", tk.BlockClear, store.ClearCIGreen, published)
	}
	if !tk.Approved {
		t.Errorf("%s lost its approval when blocked", cseTask)
	}

	// A success at another head does not clear the block.
	other := strings.Repeat("0", len(published))
	if _, err := cistatus.RecordIfChanged(ctx, s, cseTask, other, hook.Status{Schema: hook.StatusSchema, State: "success", Checks: []hook.StatusCheck{}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := clearBlocks(ctx, Env{Stdout: &out, Stderr: &out}, s, cfg, project.PathsAt(root), "test", &out); err != nil {
		t.Fatalf("clearBlocks: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), "retried") {
		t.Errorf("a success at %s cleared the block of %s published at %s:\n%s", other, cseTask, published, out.String())
	}
	if st, _ := statusOf(t, s, cseTask); st != store.TaskBlocked {
		t.Fatalf("%s = %s after a success at another head, want blocked", cseTask, st)
	}

	// The hook now reports success at the published head: the run's keeper pass clears the block.
	if err := os.WriteFile(filepath.Join(forgeDir, "release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, end, _ := ecbStart(t, root)
	logs := runwOutput(r.stdout, r.stderr)
	runwEventuallyUntil(t, "the task to turn ci-green or mergeable once CI passes at its head", logs, end, func() bool {
		st, _ := statusOf(t, s, cseTask)
		return st == store.TaskCIGreen || st == store.TaskMergeable
	})
	runwEventuallyUntil(t, "the run to print that the block cleared", logs, end, func() bool {
		return strings.Contains(r.stdout.String(), cseTask+": retried (clears when CI at "+strx.Short(published)+" passes)")
	})

	tk, err = s.GetTask(ctx, cseTask)
	if err != nil {
		t.Fatal(err)
	}
	if !tk.Approved || tk.SentBack || tk.BlockClear != nil {
		t.Errorf("%s = %+v, want approved, not sent back and no block condition left", cseTask, tk)
	}
	sts := ecbCIStatuses(t, s)
	if len(sts) == 0 || sts[len(sts)-1][0] != published || sts[len(sts)-1][1] != "success" {
		t.Errorf("ci-status events = %v, want the last a success at %s", sts, published)
	}
	for _, st := range sts[:len(sts)-1] {
		if st[0] == published && st[1] == "success" {
			t.Errorf("ci-status events = %v: a success at %s before CI turned green", sts, published)
		}
	}
}
