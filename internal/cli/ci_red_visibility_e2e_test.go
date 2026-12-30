//go:build e2e

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests publish a task to a bare remote with the fake runner and a scripted status hook
// (the fake forge), make its CI red on a stale base and then red again on the new head, and
// check what `mill needs` and the keeper history (store.RecentKeeperActions, which the
// dashboard reads) say at each step. Polls and waits take milliseconds; time is injected.

// ciRedVisNeeds waits until `mill needs` prints want and returns its output.
func ciRedVisNeeds(t *testing.T, root, want string) string {
	t.Helper()
	return sweCIRedVisNeedsUntil(t, root, want, testenv.End{})
}

// sweCIRedVisNeedsUntil is ciRedVisNeeds that also fails at once when end, the end of what
// should make `mill needs` print want, comes first. A zero End never ends.
func sweCIRedVisNeedsUntil(t *testing.T, root, want string, end testenv.End) string {
	t.Helper()
	var out string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("mill needs last printed:\n%s", out)
		}
	})
	testenv.EventuallyUntil(t, "mill needs to say "+want, func() bool {
		out = cseRun(t, root, "needs").stdout
		return strings.Contains(out, want)
	}, end)
	return out
}

// ciRedVisActions returns the keeper actions of goal g1 the dashboard reads, oldest first.
func ciRedVisActions(t *testing.T, s *store.Store) []store.KeeperAction {
	t.Helper()
	acts, err := s.RecentKeeperActions(context.Background(), "g1", 50)
	if err != nil {
		t.Fatal(err)
	}
	slices.Reverse(acts)
	return acts
}

// ciRedVisAction returns the first action of kind for the task, failing when there is none.
func ciRedVisAction(t *testing.T, s *store.Store, kind string) store.KeeperAction {
	t.Helper()
	acts := ciRedVisActions(t, s)
	for _, a := range acts {
		if a.Kind == kind && a.TaskID == cseTask {
			return a
		}
	}
	t.Fatalf("keeper actions = %+v, want one of kind %s for %s", acts, kind, cseTask)
	return store.KeeperAction{}
}

// ciRedVisMoveBase pushes a new commit to the remote's main from a second clone, so that the
// published commit's base is stale, and returns the new tip.
func ciRedVisMoveBase(t *testing.T, bare string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gitC(t, t.TempDir(), "clone", "-q", "-b", "main", bare, other)
	if err := os.WriteFile(filepath.Join(other, "base.txt"), []byte("moved\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, other, "add", "base.txt")
	gitC(t, other, "commit", "-q", "-m", "move the base")
	gitC(t, other, "push", "-q", "origin", "HEAD:main")
	return strings.TrimSpace(gitC(t, other, "rev-parse", "HEAD"))
}

// ciRedVisHoldStatus puts a barrier in front of the status hook h: from now on each CI status
// query takes the next number n (counted atomically, as concurrent queries may race), creates
// "entered-<n>" in g's directory and waits until the test releases "release-<n>" or "all";
// other events pass straight through. Which query is the CI fixer's is not known in advance:
// the CI poll round and the merge timer's keeper pass of `mill run` query concurrently, and
// each re-checks before queueing the fixer, so ciRedVisHoldFixer decides per query.
func ciRedVisHoldStatus(t *testing.T, root string, h *ciPollHook, g *gates) {
	t.Helper()
	q := filepath.Join(g.dir, "queries")
	// The barrier's file name holds the query's number, which the quoted path cannot expand.
	hold := strings.ReplaceAll(g.hold("release-@N@"), "@N@", `'"$n"'`)
	script := `in=$(cat); case "$in" in *'"event":"ready"'*) printf '%s' "$in" | exec sh ` + testenv.Quote(filepath.Join(h.dir, "status.sh")) + `;; esac
case "$in" in *'"event":"status"'*)
mkdir -p ` + testenv.Quote(q) + `
n=1; until mkdir ` + testenv.Quote(q) + `/"$n" 2>/dev/null; do n=$((n+1)); done
export n
: > ` + testenv.Quote(g.dir) + `/entered-"$n"
` + hold + `;;
esac
printf '%s' "$in" | exec sh ` + testenv.Quote(filepath.Join(h.dir, "status.sh")) + `
`
	sh := filepath.Join(g.dir, "held-status.sh")
	testenv.WriteExecutable(t, sh, []byte(script))
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	old := `status = "sh ` + filepath.Join(h.dir, "status.sh") + `"`
	if !strings.Contains(string(raw), old) {
		t.Fatalf("config lacks %s:\n%s", old, raw)
	}
	cfg := strings.Replace(string(raw), old, `status = "sh `+sh+`"`, 1)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ciRedVisRunWatch starts `mill run` with watching enabled in root, with an injected clock and
// millisecond polls. Its first merge check's keeper pass and its first CI poll round run and
// queue the CI fixer, which its keeper work worker runs; no further check, pass or CI poll round
// runs until the run is stopped. stop cancels it and waits for it to exit.
// end is closed once it has returned: the End of waits for what the watch should do.
func ciRedVisRunWatch(t *testing.T, root string) (stop func(), end testenv.End) {
	t.Helper()
	// The store stamps events with its own clock: the end of the fixer's work, stamped with this
	// one, must not come before the CI failure it is about, so this clock is fixed after any
	// time the test runs at.
	now := time.Date(2100, 1, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	idle := func(ctx context.Context, _ time.Duration) bool { <-ctx.Done(); return false }
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			EventsPoll: groupBPoll, Now: func() time.Time { return now }, KeepWait: idle, MergeWait: idle, CIPollWait: idle, RunWatch: true}, []string{"run"})
	})
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		if code := r.finish(t); code != ExitOK {
			t.Errorf("mill run = %d\nstdout:\n%s\nstderr:\n%s", code, r.stdout, r.stderr)
		}
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("mill run printed:\n%s\nstderr:\n%s", r.stdout, r.stderr)
		}
		stop()
	})
	return stop, testenv.End{What: "mill run returned", C: r.exited}
}

// ciRedVisRunningFix returns the ci-fix keeper work of the task and whether it runs.
func ciRedVisRunningFix(t *testing.T, s *store.Store) store.Command {
	t.Helper()
	q, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range q {
		if w.Kind == store.CommandCIFix && w.TaskID == cseTask && w.State == store.CommandRunning {
			return w
		}
	}
	t.Fatalf("keeper work = %+v, want a running %s for %s", q, store.CommandCIFix, cseTask)
	return store.Command{}
}

// ciRedVisCIFixRunning reports whether the ci-fix keeper work of the task runs.
func ciRedVisCIFixRunning(t *testing.T, s *store.Store) bool {
	t.Helper()
	q, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return slices.ContainsFunc(q, func(w store.Command) bool {
		return w.Kind == store.CommandCIFix && w.TaskID == cseTask && w.State == store.CommandRunning
	})
}

// ciRedVisHoldFixer releases the status queries held by ciRedVisHoldStatus, in order, while
// the task's ci-fix work does not run: those are the keeper pass's and the CI poll round's.
// It returns once a held query finds the work running and keeps that query held. The fixer
// queries CI only while its work runs, so its query has not been released: the fixer is held
// at its query or before it until the test releases "all".
func ciRedVisHoldFixer(t *testing.T, s *store.Store, g *gates, end testenv.End) {
	t.Helper()
	for n := 1; ; n++ {
		entered := filepath.Join(g.dir, fmt.Sprintf("entered-%d", n))
		testenv.EventuallyUntil(t, fmt.Sprintf("status query %d to be held", n), func() bool {
			_, err := os.Stat(entered)
			return err == nil
		}, end)
		if ciRedVisCIFixRunning(t, s) {
			return
		}
		g.release(t, fmt.Sprintf("release-%d", n))
	}
}

func TestCIRedVisibilityStaleBaseRerunAndFailedFixAreShownInNeedsAndKeeperHistory(t *testing.T) {
	t.Parallel()
	root, bare, s, h := cseSetup(t)
	ctx := context.Background()
	red := ciPollPublishedSHA(t, s, cseTask)
	unit := hook.StatusCheck{Name: "unit", State: "failure", Summary: "FAIL TestA"}

	// CI is red at the published head while the remote's main has moved on.
	newBase := ciRedVisMoveBase(t, bare)
	cseStatus(t, h, "failure", unit)
	cseRun(t, root, "sync")
	redText := "CI red at " + red[:8] + ": unit"
	ciRedVisNeeds(t, root, redText)

	// The keeper restacks the task onto the new main and republishes it.
	cseRun(t, root, "keep", "g1")
	fresh := ciPollPublishedSHA(t, s, cseTask)
	if fresh == red {
		t.Fatalf("%s was not republished after the keeper pass; head is still %s", cseTask, red)
	}
	if got := strings.TrimSpace(gitC(t, bare, "merge-base", fresh, newBase)); got != newBase {
		t.Fatalf("republished head %s is not on the new main %s (merge base %s)", fresh, newBase, got)
	}
	cseStatus(t, h, "pending")
	out := ciRedVisNeeds(t, root, "re-testing on the new main")
	if !strings.Contains(out, redText) {
		t.Errorf("needs after the restack lacks %q:\n%s", redText, out)
	}

	acts := ciRedVisActions(t, s)
	if a := ciRedVisAction(t, s, store.KeeperActionCIRed); a.Detail != red || !slices.Equal(a.Checks, []string{"unit"}) {
		t.Errorf("ci-red action = %+v, want sha %s and check unit (all: %+v)", a, red, acts)
	}
	if a := ciRedVisAction(t, s, store.KeeperActionCIStaleBase); a.Detail != newBase {
		t.Errorf("ci-stale-base action = %+v, want target %s (all: %+v)", a, newBase, acts)
	}

	// CI fails again on the new head. The watch of `mill run` queues the CI fixer and runs it
	// as keeper work; the fake forge holds the fixer at its own CI query or before it.
	cseStatus(t, h, "failure", unit)
	cseRun(t, root, "sync")
	ciRedVisNeeds(t, root, "CI red at "+fresh[:8]+": unit")
	g := newGates(t)
	ciRedVisHoldStatus(t, root, h, g)
	stop, keepEnd := ciRedVisRunWatch(t, root)
	ciRedVisHoldFixer(t, s, g, keepEnd)
	w := ciRedVisRunningFix(t, s)
	if w.Reason != "CI failed at "+fresh {
		t.Errorf("CI fix reason = %q, want the failure at %s", w.Reason, fresh)
	}
	sweCIRedVisNeedsUntil(t, root, "CI fix running for unit", keepEnd)

	// The fixer fails: the base is gone when it goes on. Whether the fixer is still before its
	// check that the task did not merge (which fetches) or already past it is not known, so
	// the fetch no longer brings origin/main back. Whichever step finds the base gone reports
	// the same reason: the remote has no branch main.
	gitC(t, root, "config", "remote.origin.fetch", "+refs/heads/none/*:refs/remotes/origin/none/*")
	gitC(t, root, "update-ref", "-d", "refs/remotes/origin/main")
	g.release(t, "all")
	var ended store.Command
	testenv.EventuallyUntil(t, "the CI fixer to end", func() bool {
		var ok bool
		var err error
		ended, ok, err = s.LatestEndedCommand(ctx, store.CommandCIFix, cseTask)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}, keepEnd)
	stop()
	if !strings.Contains(ended.Outcome, "remote origin has no branch main") {
		t.Fatalf("CI fix outcome = %q, want it to say remote origin has no branch main", ended.Outcome)
	}
	if ended.ID != w.ID || ended.State != store.CommandFailed {
		t.Fatalf("CI fix ended as %+v, want work %d failed for the missing base (outcome %q)", ended, w.ID, ended.Outcome)
	}
	out = ciRedVisNeeds(t, root, "CI fix failed: "+ended.Outcome)
	if strings.Contains(out, "CI fix running") {
		t.Errorf("needs still says the CI fix runs after it failed:\n%s", out)
	}
	if a := ciRedVisAction(t, s, store.KeeperActionCIFixFailed); a.Detail != ended.Outcome {
		t.Errorf("ci-fix-failed action = %+v, want detail %q (all: %+v)", a, ended.Outcome, ciRedVisActions(t, s))
	}
}
