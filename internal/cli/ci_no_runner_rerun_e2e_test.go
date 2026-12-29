//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests publish a task to a bare remote with the fake runner and a fake forge (a status
// hook script). A CI check cancelled before it got a runner makes the keeper re-run CI, which
// is no CI failure: no fixer starts and the task is not sent back. A no-runner check recorded
// for a head that is no longer the published one causes no re-run. Time is injected and every
// wait is a testenv wait.

// cnreForge is the fake forge of a published task.
type cnreForge struct {
	dir string
}

// cnreSetup makes a repo with the goal g1 whose one task g1/a is published by `mill run g1`
// with ci_fix on and a status hook that reports plain pending CI. The hook reports the
// no-runner check once "noRunner" exists in the forge directory, and success once it has been
// asked to re-run. It records each rerun document in "reruns" and each status query in "queries".
func cnreSetup(t *testing.T) (root string, f cnreForge, s *store.Store) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{cseTask: "a.txt"}), "ci_fix = true\n")
	addRemote(t, root)
	f = cnreForge{dir: t.TempDir()}
	doc := func(state string, checks ...hook.StatusCheck) string {
		b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, Checks: append([]hook.StatusCheck{}, checks...)})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	noRunner := hook.StatusCheck{Name: "build", State: "pending", Cancelled: hook.CancelledNoRunner}
	for name, body := range map[string]string{
		"pending.json":   doc("pending"),
		"no-runner.json": doc("pending", noRunner),
		"success.json":   doc("success"),
	} {
		if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	q := func(name string) string { return testenv.Quote(filepath.Join(f.dir, name)) }
	script := `in=$(cat); doc=$(printf '%s' "$in" | tr -d '\n')
case "$MILL_HOOK_EVENT" in
rerun) printf '%s\n' "$doc" >> ` + q("reruns") + `; : > ` + q("rerun") + `; exit 0;;
pr-state) printf '{"schema":"mill/pr-state@1","number":1,"state":"open","target":"main","url":""}\n'; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
status) echo q >> ` + q("queries") + `;;
*) exit 0;;
esac
if [ -f ` + q("rerun") + ` ]; then cat ` + q("success.json") + `
elif [ -f ` + q("noRunner") + ` ]; then cat ` + q("no-runner.json") + `
else cat ` + q("pending.json") + `; fi
`
	statusSh := filepath.Join(f.dir, "status.sh")
	testenv.WriteExecutable(t, statusSh, []byte(script))

	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `publish = "manual"`, `publish = "auto"`, 1)
	top := "status = \"sh " + statusSh + "\"\nstatus_interval = \"1ms\"\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(top+cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "CI", schedTask{id: "a", file: "a.txt"}))
	cseRun(t, root, "run", "g1")
	s = openTestStore(t, root)
	if st, _ := statusOf(t, s, cseTask); st != store.TaskPublished {
		t.Fatalf("%s = %s, want published", cseTask, st)
	}
	// The setup run polled CI once without a no-runner check; start from a clean forge log.
	for _, name := range []string{"reruns", "queries", "rerun"} {
		if err := os.Remove(filepath.Join(f.dir, name)); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return root, f, s
}

// lines returns the lines of the forge's file name, none when it does not exist yet.
func (f cnreForge) lines(t *testing.T, name string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimRight(string(b), "\n"), "\n")
}

// cnreStart runs `mill run g1` with watching and millisecond waits (CI poll, merge check and
// keeper) in a goroutine. It returns the run and its End, closed when cli.Run returns. At
// cleanup the run is cancelled and waited for.
func cnreStart(t *testing.T, root string) (*asyncRun, testenv.End) {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	end := make(chan struct{})
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		defer close(end)
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
			Now:        func() time.Time { return now },
			KeepWait:   func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			MergeWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			CIPollWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
			RunWatch:   true}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		cancel()
		r.finish(t)
	})
	return r, testenv.End{What: "mill run returned", C: end}
}

// cnreEvents returns the data of the events of kind of g1/a.
func cnreEvents(t *testing.T, s *store.Store, kind string) []map[string]any {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), cseTask)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != kind {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func TestE2ECINoRunnerCancelledCheckIsRerunNotFixed(t *testing.T) {
	t.Parallel()
	root, f, s := cnreSetup(t)
	ctx := context.Background()
	attempts, err := s.MaxAttemptN(ctx, cseTask)
	if err != nil {
		t.Fatal(err)
	}
	published := ciPollPublishedSHA(t, s, cseTask)
	if err := os.WriteFile(filepath.Join(f.dir, "noRunner"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r, end := cnreStart(t, root)
	logs := runwOutput(r.stdout, r.stderr)

	runwEventuallyUntil(t, "the status hook to receive a rerun event", logs, end, func() bool { return len(f.lines(t, "reruns")) > 0 })
	runwEventuallyUntil(t, "a ci-rerun event with reason no-runner for the published head", logs, end, func() bool {
		evs := cnreEvents(t, s, "ci-rerun")
		return len(evs) > 0
	})
	runwEventuallyUntil(t, "CI success to be recorded", logs, end, func() bool {
		rec, found, err := cistatus.Latest(ctx, s, cseTask)
		if err != nil {
			t.Fatal(err)
		}
		return found && rec.State == "success" && rec.SHA == published
	})
	// Later polls see success and must not re-run again: wait for two more status queries.
	n := len(f.lines(t, "queries"))
	runwEventuallyUntil(t, "later CI polls after the success", logs, end, func() bool { return len(f.lines(t, "queries")) >= n+2 })

	if got := f.lines(t, "reruns"); len(got) != 1 {
		t.Fatalf("the hook received %d rerun events, want exactly one: %v", len(got), got)
	} else if !strings.Contains(got[0], `"head_sha":"`+published+`"`) {
		t.Errorf("the rerun event does not name the published head %s: %s", published, got[0])
	}
	reruns := cnreEvents(t, s, "ci-rerun")
	if len(reruns) != 1 || reruns[0]["reason"] != store.CIRerunReasonNoRunner || reruns[0]["sha"] != published {
		t.Errorf("ci-rerun events = %v, want one with reason %s at %s", reruns, store.CIRerunReasonNoRunner, published)
	}
	if flaky := cnreEvents(t, s, "ci-flaky"); len(flaky) != 0 {
		t.Errorf("ci-flaky events = %v, want none: a no-runner re-run is no flaky test", flaky)
	}
	cnreWantNoFixer(t, s, attempts)
}

func TestE2ECINoRunnerCheckOnSupersededHeadCausesNoRerun(t *testing.T) {
	t.Parallel()
	root, f, s := cnreSetup(t)
	ctx := context.Background()
	attempts, err := s.MaxAttemptN(ctx, cseTask)
	if err != nil {
		t.Fatal(err)
	}
	published := ciPollPublishedSHA(t, s, cseTask)
	// An older head's CI record carries the no-runner check; the hook reports the current head
	// as plainly pending.
	old := strings.Repeat("0", len(published))
	st := hook.Status{Schema: hook.StatusSchema, State: "pending", Checks: []hook.StatusCheck{{Name: "build", State: "pending", Cancelled: hook.CancelledNoRunner}}}
	if _, err := cistatus.RecordIfChanged(ctx, s, cseTask, old, st); err != nil {
		t.Fatal(err)
	}
	r, end := cnreStart(t, root)
	logs := runwOutput(r.stdout, r.stderr)

	runwEventuallyUntil(t, "the CI record of the published head to supersede the old one", logs, end, func() bool {
		rec, found, err := cistatus.Latest(ctx, s, cseTask)
		if err != nil {
			t.Fatal(err)
		}
		return found && rec.SHA == published
	})
	n := len(f.lines(t, "queries"))
	runwEventuallyUntil(t, "later CI polls after the head's record", logs, end, func() bool { return len(f.lines(t, "queries")) >= n+3 })

	if got := f.lines(t, "reruns"); len(got) != 0 {
		t.Errorf("the hook received rerun events %v, want none for a no-runner check on a superseded head", got)
	}
	if evs := cnreEvents(t, s, "ci-rerun"); len(evs) != 0 {
		t.Errorf("ci-rerun events = %v, want none", evs)
	}
	cnreWantNoFixer(t, s, attempts)
}

// cnreWantNoFixer fails when a CI fixer ran for g1/a: it has no ci-fix-started event, no new
// attempt, and is still approved, published and not sent back.
func cnreWantNoFixer(t *testing.T, s *store.Store, attempts int) {
	t.Helper()
	ctx := context.Background()
	if n := len(cnreEvents(t, s, keeper.CIFixStartedEvent)); n != 0 {
		t.Errorf("%s has %d %s events, want none", cseTask, n, keeper.CIFixStartedEvent)
	}
	if got, err := s.MaxAttemptN(ctx, cseTask); err != nil || got != attempts {
		t.Errorf("attempts of %s = %d (%v), want unchanged %d: no fixer runs", cseTask, got, err, attempts)
	}
	tk, err := s.GetTask(ctx, cseTask)
	if err != nil || !tk.Approved || tk.SentBack || !store.IsPublished(tk.Status) {
		t.Errorf("%s = %+v (%v), want still approved, published and not sent back", cseTask, tk, err)
	}
}
