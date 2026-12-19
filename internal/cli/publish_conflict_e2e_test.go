//go:build e2e

package cli

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	// pceResolves is a resolver step that settles the conflict in a.txt.
	pceResolves = `{"output": {"summary": "kept both sides", "resolved": ["a.txt"]}, "files": {"a.txt": "resolved\n"}}`
	// pceGivesUp is a resolver step that leaves the conflict markers in place.
	pceGivesUp = `{"output": {"summary": "the two a.txt cannot be merged", "resolved": []}}`
)

// pceQueued makes a repo whose goal g1 has one task a, writing a.txt, verified, approved and
// queued (publish = "auto" without a remote), then adds a remote whose main moved on with a
// conflicting a.txt. resolver is a's fake resolver step. a's check waits on barrier a-gate,
// released so far: a test that removes the release file holds the next gate.
func pceQueued(t *testing.T, g *gates, resolver string) (root, bare string) {
	t.Helper()
	root = rarRepo(t, `{"tasks": {"g1/a": {
  "implementer": [{`+rarDone+`, "files": {"a.txt": "x\n"}}],
  "verifier": [`+rarPass+`],
  "resolver": [`+resolver+`]}}}`, "max_parallel = 1\nmax_parallel_gates = 1\nmax_in_flight = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Conflict", schedTask{id: "a", file: "a.txt", barrier: "a-gate"}))
	g.release(t, "a-gate")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	if tk := rpbTask(t, openTestStore(t, root), "g1/a"); tk.Status != store.TaskVerified || !tk.Approved {
		t.Fatalf("g1/a = %s, approved %v, want verified and queued", tk.Status, tk.Approved)
	}
	bare = addRemote(t, root)
	pceMoveMain(t, bare, "a.txt")
	return root, bare
}

// pceMoveMain commits name on the forge's main, conflicting with a task writing it.
func pceMoveMain(t *testing.T, bare, name string) {
	t.Helper()
	f := forge(t, bare)
	forgeCommit(t, f, name, "forge\n", "conflicting "+name)
	gitC(t, f, "push", "-q", "origin", "main")
}

// pceAssertPublished checks that task id is published, that the remote review ref holds the
// recorded published commit with the resolution on top of the forge's main, and that the moved
// head passed the gate.
func pceAssertPublished(t *testing.T, root, bare, id, file string) {
	t.Helper()
	s := openTestStore(t, root)
	if tk := rpbTask(t, s, id); tk.Status != store.TaskPublished || tk.PublishBlocked != 0 {
		t.Fatalf("%s = %s (%q), publish blocked %d, want published", id, tk.Status, tk.Reason, tk.PublishBlocked)
	}
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	ref := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef(id)]
	if ref == "" || ref != br.PublishedSHA {
		t.Fatalf("remote review ref of %s = %q, recorded published %q", id, ref, br.PublishedSHA)
	}
	if got := gitC(t, bare, "show", ref+":"+file); got != "resolved" {
		t.Errorf("published %s = %q, want the resolution", file, got)
	}
	if main := gitC(t, bare, "rev-parse", "main"); br.BaseSHA != main || gitC(t, bare, "merge-base", "main", ref) != main {
		t.Errorf("%s is based on %s, want the forge's main %s", id, br.BaseSHA, main)
	}
	if br.GateSHA != br.HeadSHA {
		t.Errorf("%s gated at %s, head %s: the moved head was not gated", id, br.GateSHA, br.HeadSHA)
	}
}

// pceAssertAttempts checks the number of attempts of task id per role.
func pceAssertAttempts(t *testing.T, root, id string, want map[string]int) {
	t.Helper()
	if got := rebaseResolveRoles(t, openTestStore(t, root), id); !maps.Equal(got, want) {
		t.Errorf("attempts of %s by role = %v, want %v", id, got, want)
	}
}

// pceAssertBlocked checks that task id is blocked, still approved, with the resolver's failure
// and that nothing was published.
func pceAssertBlocked(t *testing.T, root, bare, id string) store.Task {
	t.Helper()
	tk := rpbTask(t, openTestStore(t, root), id)
	if tk.Status != store.TaskBlocked || !tk.Approved || !strings.Contains(tk.Reason, "the two a.txt cannot be merged") {
		t.Fatalf("%s = %s (%q), approved %v, want blocked with the resolver's failure", id, tk.Status, tk.Reason, tk.Approved)
	}
	if ref, ok := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef(id)]; ok {
		t.Errorf("%s was published at %s although its resolution failed", id, ref)
	}
	return tk
}

func TestPublishConflictResolvedByKeepDrain(t *testing.T) {
	t.Parallel()
	root, bare := pceQueued(t, newGates(t), pceResolves)

	r := groupBRun(t, root, "keep")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	// The second verifier attempt checks the resolution.
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 1, "verifier": 2})
}

func TestPublishConflictResolvedByRunDrain(t *testing.T) {
	t.Parallel()
	root, bare, r, code := rarConflictRun(t, filepath.Join(t.TempDir(), "agents"), pceResolves)
	if code != ExitOK {
		t.Fatalf("run: exit code %d\n%s\n%s", code, r.stdout, r.stderr)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 1, "verifier": 2})
}

// A keeper pass records the failure as a restack block, which the next pass retries.
func TestPublishConflictFailedResolutionInKeepIsRetriedByTheNextKeep(t *testing.T) {
	t.Parallel()
	root, bare := pceQueued(t, newGates(t), pceGivesUp)

	if r := groupBRun(t, root, "keep"); r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	pceAssertBlocked(t, root, bare, "g1/a")
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 1, "verifier": 1})

	e2eResolveSetResolver(t, root, "g1/a", "["+pceResolves+"]")
	if r := groupBRun(t, root, "keep"); r.code != ExitOK {
		t.Fatalf("second keep: %+v", r)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 2, "verifier": 2})
}

func TestPublishConflictFailedResolutionInRunThenTaskRebase(t *testing.T) {
	t.Parallel()
	root, bare, r, code := rarConflictRun(t, filepath.Join(t.TempDir(), "agents"), pceGivesUp)
	if code != ExitNotVerified {
		t.Fatalf("run: exit code %d, want %d\n%s\n%s", code, ExitNotVerified, r.stdout, r.stderr)
	}
	tk := pceAssertBlocked(t, root, bare, "g1/a")
	if tk.PublishBlocked == 0 {
		t.Errorf("g1/a is not publish-blocked: %q", tk.Reason)
	}
	if !strings.Contains(r.stdout.String(), tk.Reason) {
		t.Errorf("the run does not print the failure %q:\n%s", tk.Reason, r.stdout)
	}
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 1, "verifier": 1})

	e2eResolveSetResolver(t, root, "g1/a", "["+pceResolves+"]")
	if r := groupBRun(t, root, "task", "rebase", "g1/a"); r.code != ExitOK {
		t.Fatalf("task rebase: %+v", r)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 2, "verifier": 2})
}

func TestPublishConflictWaitsForTheTakenSlotUntilALaterMergeCheck(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	// q's implementer holds the only agent slot on barrier q-agent, then q its gate on q-gate.
	// Two gate slots leave one for a's gate after the move.
	root := rarRepo(t, `{"tasks": {
  "g1/a": {"implementer": [{`+rarDone+`, "files": {"a.txt": "x\n"}}], "verifier": [`+rarPass+`],
           "resolver": [`+pceResolves+`]},
  "g2/q": {"implementer": [{"shell": `+rmrShell(t, log, g.dir, "q-agent")+`, `+rarDone+`, "files": {"q.txt": "q\n"}}],
           "verifier": [`+rarPass+`]}}}`, "max_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Conflict", schedTask{id: "a", file: "a.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	s := openTestStore(t, root)
	// Blocked, so that no merge check takes a before q holds the slot.
	if err := s.SetTaskStatus(context.Background(), "g1/a", store.TaskBlocked, "", "held by the test"); err != nil {
		t.Fatal(err)
	}
	bare := addRemote(t, root)
	pceMoveMain(t, bare, "a.txt")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "q-gate"}))

	// Each merge wait reports that the check before it ended, and waits for the test to ask
	// for the next one.
	waiting, next := make(chan struct{}), make(chan struct{})
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		select {
		case waiting <- struct{}{}:
		case <-ctx.Done():
			return false
		}
		select {
		case <-next:
			return true
		case <-ctx.Done():
			return false
		}
	})
	checked := func() {
		t.Helper()
		waitSched(t, r, "a merge check to end", func() bool {
			select {
			case <-waiting:
				return true
			default:
				return false
			}
		})
	}
	checked()
	waitSched(t, r, "q's agent to take the slot", func() bool {
		_, started := rmrMaxConcurrent(t, log)
		return started == 1
	})
	rarUnblock(t, s, "g1/a")

	// The first pass that sees a queued: the slot is q's.
	next <- struct{}{}
	checked()
	// The check does not wait for its keeper pass: wait for what the pass reports.
	waitSched(t, r, "the pass to say that g1/a waits for the slot", func() bool {
		return strings.Contains(r.stdout.String(), "waits for a free agent slot (max_parallel)")
	})
	if tk := rpbTask(t, s, "g1/a"); tk.Status != store.TaskVerified || !tk.Approved {
		t.Fatalf("g1/a = %s (%q), approved %v, want verified and queued\n%s", tk.Status, tk.Reason, tk.Approved, r.stdout)
	}
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "verifier": 1})

	// q gives the slot up for its gate; the next pass resolves a.
	g.release(t, "q-agent")
	waitHeld(t, s, r, "g2/q")
	next <- struct{}{}
	checked()
	waitStatus(t, s, r, "g1/a", store.TaskPublished)
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	pceAssertAttempts(t, root, "g1/a", map[string]int{"implementer": 1, "resolver": 1, "verifier": 2})
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Errorf("g2/q = %s/%s, want still held in its gate", st, ph)
	}
}

// pceViews returns the output of mill goal show g1, mill watch --once and mill needs.
func pceViews(t *testing.T, root string) (show, watch, needs string) {
	t.Helper()
	var out []string
	for _, args := range [][]string{{"goal", "show", "g1"}, {"watch", "--once"}, {"needs"}} {
		r := run(t, root, nil, args...)
		if r.code != ExitOK {
			t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
		}
		out = append(out, r.stdout)
	}
	return out[0], out[1], out[2]
}

func TestPublishConflictViewsShowTheMovePhaseAndNoRetry(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	root, bare := pceQueued(t, g, pceGivesUp)
	s := openTestStore(t, root)
	if err := s.BlockPublish(context.Background(), "g1/a", 0, "old publish failure"); err != nil {
		t.Fatal(err)
	}
	retries := []string{"mill task retry g1/a", "--retry-blocked", "mill task rebase g1/a"}
	asksRetry := func(needs string) bool {
		for _, c := range retries {
			if strings.Contains(needs, c) {
				return true
			}
		}
		return false
	}
	if _, _, needs := pceViews(t, root); !asksRetry(needs) {
		t.Fatalf("needs does not ask to retry the blocked g1/a:\n%s", needs)
	}

	// The next command holds its resolver on barrier resolve and its gate on a-gate.
	e2eResolveSetResolver(t, root, "g1/a", `[{"shell": `+rmrShell(t, log, g.dir, "resolve")+
		`, "output": {"summary": "kept both sides", "resolved": ["a.txt"]}, "files": {"a.txt": "resolved\n"}}]`)
	if err := os.Remove(filepath.Join(g.dir, "a-gate")); err != nil {
		t.Fatal(err)
	}
	r := rmrStartArgs(t, root, g, nil, "task", "rebase", "g1/a")
	moving := func(phase string) {
		t.Helper()
		waitSched(t, r, "g1/a to show "+phase, func() bool {
			claims, err := s.ClaimedTasks(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			return claims["g1/a"].MovePhase == phase
		})
		show, watch, needs := pceViews(t, root)
		for name, out := range map[string]string{"goal show": show, "watch": watch, "needs": needs} {
			if !strings.Contains(out, phase) {
				t.Errorf("%s does not show %q:\n%s", name, phase, out)
			}
		}
		if asksRetry(needs) {
			t.Errorf("needs asks to retry g1/a while it is %s:\n%s", phase, needs)
		}
	}
	moving(store.MovePhaseResolving([]string{"a.txt"}))
	g.release(t, "resolve")
	moving(store.MovePhaseGating)
	g.release(t, "a-gate")
	if code := r.finish(t); code != ExitOK {
		t.Fatalf("task rebase: exit code %d\n%s\n%s", code, r.stdout, r.stderr)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
}

func TestPublishConflictRunShowsWaitingReasonsUntilTasksStart(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	task := func(name, file string) string {
		return `{"implementer": [{"shell": ` + rmrShell(t, log, g.dir, name+"-agent") + `, ` + rarDone +
			`, "files": {"` + file + `": "` + name + `\n"}}], "verifier": [` + rarPass + `]}`
	}
	// a and b share s.txt; c only needs the agent slot, of which there is one.
	root := schedRepoCfg(t, `{"tasks": {"g1/a": `+task("a", "s.txt")+`, "g1/b": `+task("b", "s.txt")+
		`, "g1/c": `+task("c", "c.txt")+`}}`, "max_parallel = 1\nmax_parallel_gates = 3\nmax_in_flight = 3\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Waits",
		schedTask{id: "a", file: "s.txt", barrier: "a-gate"},
		schedTask{id: "b", file: "s.txt"},
		schedTask{id: "c", file: "c.txt"}))
	s := openTestStore(t, root)
	r := startRun(t, root, g)

	shares := "\nb: waiting: shares s.txt with g1/a (running)\n"
	slot := "\nc: waiting for a free agent slot (max_parallel = 1)\n"
	show := func() string {
		t.Helper()
		res := run(t, root, nil, "goal", "show", "g1")
		if res.code != ExitOK {
			t.Fatalf("goal show: %+v", res)
		}
		return res.stdout
	}
	waitSched(t, r, "both waiting reasons", func() bool {
		out := show()
		return strings.Contains(out, shares) && strings.Contains(out, slot)
	})

	// a goes into its gate and gives up the slot: c starts and loses its reason.
	g.release(t, "a-agent")
	waitStatus(t, s, r, "g1/c", store.TaskRunning)
	if out := show(); strings.Contains(out, "\nc: waiting") || !strings.Contains(out, shares) {
		t.Errorf("goal show after c started:\n%s", out)
	}

	// a ends: b starts and loses its reason.
	g.release(t, "a-gate", "c-agent")
	waitStatus(t, s, r, "g1/b", store.TaskRunning)
	if out := show(); strings.Contains(out, "\nb: waiting") || strings.Contains(out, "\nc: waiting") {
		t.Errorf("goal show after b started:\n%s", out)
	}
	g.release(t, "b-agent")
	if code := r.finish(t); code != ExitOK {
		t.Errorf("run: exit code %d\n%s\n%s", code, r.stdout, r.stderr)
	}
}
