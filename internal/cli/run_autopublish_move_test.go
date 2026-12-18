package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// ramRepo makes a repo with publish = "auto", the given fake script and parallelism config
// lines, and a bare remote, with goal g1 approved: p, and c depending on p, its gate held on
// barrier g1-c. It returns the repo and the bare remote.
func ramRepo(t *testing.T, g *gates, script, parallel string) (root, bare string) {
	t.Helper()
	root = schedRepoCfg(t, script, parallel)
	path := filepath.Join(root, ".mill", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `publish = "manual"`, `publish = "auto"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and child",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", barrier: "g1-c", deps: []string{"p"}}))
	return root, addRemote(t, root)
}

// ramStart starts `mill run` (every goal) with watching enabled. Its merge checks run every
// millisecond until one finds g1/p landed; then the merge timer parks (parked is set) until
// the run ends, so only the auto-publish of the run's tasks can move g1/c afterwards.
func ramStart(t *testing.T, root string, g *gates, s *store.Store) (r *asyncRun, parked *atomic.Bool) {
	t.Helper()
	parked = &atomic.Bool{}
	r = rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		if st, _ := statusOf(t, s, "g1/p"); st == store.TaskLanded {
			parked.Store(true)
			<-ctx.Done()
			return false
		}
		return rwSleep(ctx)
	})
	return r, parked
}

// ramLandParent waits until the run holds g1/c in its gate with g1/p published, merges p on
// the forge (with conflict, after a commit to the forge's main that conflicts with c's
// c.txt), and waits until a merge check landed it and the merge timer parked.
func ramLandParent(t *testing.T, s *store.Store, r *asyncRun, f string, parked *atomic.Bool, conflict bool) (head string) {
	t.Helper()
	waitHeld(t, s, r, "g1/c")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	head, base := rmrHead(t, s, "g1/c")
	if base != "mill/g1/p" {
		t.Fatalf("g1/c is based on %q, want mill/g1/p", base)
	}
	if conflict {
		gitC(t, f, "pull", "-q", "--ff-only", "origin", "main")
		forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	}
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "the merge timer to park", parked.Load)
	return head
}

// ramAssertPublishedOnMain checks that g1/c is published, based on main, and that the remote
// review branch holds its published commit on top of the forge's main.
func ramAssertPublishedOnMain(t *testing.T, s *store.Store, root, bare string) {
	t.Helper()
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if b.Base != "main" {
		t.Errorf("g1/c base = %q, want main", b.Base)
	}
	ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]
	if ref == "" || ref != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %q, want the published commit %q", ref, b.PublishedSHA)
	}
	if ref != "" && gitC(t, bare, "merge-base", "main", ref) != gitC(t, bare, "rev-parse", "main") {
		t.Errorf("published g1/c %s does not hold the forge's main", ref)
	}
}

func TestRunAutoPublishMovesDependentOfLandedParentWhileOtherGoalRuns(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt", "g2/q": "q.txt"})
	root, bare := ramRepo(t, g, script, "max_parallel = 3\nmax_parallel_gates = 3\nmax_in_flight = 3\n")
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	r, parked := ramStart(t, root, g, s)

	// p publishes and lands on the forge while c is still running.
	ramLandParent(t, s, r, forge(t, bare), parked, false)
	waitHeld(t, s, r, "g2/q")
	g.release(t, "g1-c")
	waitStatus(t, s, r, "g1/c", store.TaskPublished)

	// Published while goal B's task still runs: not after the scheduler or the run ended.
	if st, ph := statusOf(t, s, "g2/q"); st != store.TaskRunning || ph != store.PhaseGate {
		t.Fatalf("g2/q = %s/%s after g1/c published, want still running in its gate", st, ph)
	}
	ramAssertPublishedOnMain(t, s, root, bare)
	out := r.stdout.String()
	if !strings.Contains(out, "moved g1/c onto main; published as review/g1/c (draft PR)") {
		t.Errorf("output does not report the move and publish of g1/c:\n%s", out)
	}
	if strings.Contains(out, "publishes when `mill sync` moves it") {
		t.Errorf("output says g1/c waits for `mill sync`:\n%s", out)
	}
	if strings.Contains(out, "Done:") {
		t.Errorf("the run reached its summary before g1/c published:\n%s", out)
	}
}

// TestRunAutoPublishMoveFailureLeavesTaskQueued is not parallel: it sets runMoveHook, which
// every run reads.
func TestRunAutoPublishMoveFailureLeavesTaskQueued(t *testing.T) {
	t.Cleanup(func() { runMoveHook = nil }) // after the run ended (cleanups run last first)
	runMoveHook = func(id string) error {
		if id == "g1/c" {
			return errors.New("injected move failure")
		}
		return nil
	}
	g := newGates(t)
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt"})
	root, bare := ramRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	s := openTestStore(t, root)
	r, parked := ramStart(t, root, g, s)

	head := ramLandParent(t, s, r, forge(t, bare), parked, false)
	g.release(t, "g1-c")
	want := "g1/c: moving it onto main failed: injected move failure; the next merge check retries, it stays approved and queued"
	waitSched(t, r, "the failed move to be reported", func() bool { return strings.Contains(r.stdout.String(), want) })

	c, err := s.GetTask(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != store.TaskVerified || !c.Approved {
		t.Errorf("g1/c = %s approved %v (%s), want verified, approved and queued", c.Status, c.Approved, c.Reason)
	}
	if h, b := rmrHead(t, s, "g1/c"); h != head || b != "mill/g1/p" {
		t.Errorf("g1/c branch = %s on %s, want unchanged %s on mill/g1/p", h, b, head)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/c"]; ok {
		t.Error("g1/c was published although its move failed")
	}
	if strings.Contains(r.stdout.String(), "moved g1/c onto main") {
		t.Errorf("output reports a move that failed:\n%s", r.stdout)
	}
}

func TestRunAutoPublishMovesWithResolverInTheTasksSlot(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	// c's own verifier, then the one checking the resolver's result.
	pass := `"verifier": [` + verdict + `, ` + verdict + `]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{"shell": ` + rmrShell(t, log, "", "") + `, ` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"shell": ` + rmrShell(t, log, "", "") + `, "output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]}
}}`
	// One agent slot: the resolver can only run in the slot c itself holds.
	root, bare := ramRepo(t, g, script, "max_parallel = 1\nmax_parallel_gates = 1\nmax_in_flight = 1\n")
	s := openTestStore(t, root)
	r, parked := ramStart(t, root, g, s)

	// p lands together with a commit that conflicts with c's c.txt.
	head := ramLandParent(t, s, r, forge(t, bare), parked, true)
	g.release(t, "g1-c")
	waitSched(t, r, "g1/c to be moved onto main and published", func() bool {
		st, _ := statusOf(t, s, "g1/c")
		if st == store.TaskBlocked {
			t.Fatalf("g1/c was blocked by the move\n%s", r.stdout)
		}
		h, b := rmrHead(t, s, "g1/c")
		// The publish is in the store before the run logs it: wait for the line too.
		return st == store.TaskPublished && b == "main" && h != head &&
			strings.Contains(r.stdout.String(), "moved g1/c onto main; published as review/g1/c (draft PR)")
	})
	ramAssertPublishedOnMain(t, s, root, bare)
	if most, started := rmrMaxConcurrent(t, log); started != 2 || most != 1 {
		t.Errorf("agents started = %d, most at once = %d; want c's implementer and its resolver, one at a time\n%s", started, most, r.stdout)
	}
	out := r.stdout.String()
	if !strings.Contains(out, "moved g1/c onto main; published as review/g1/c (draft PR)") {
		t.Errorf("output does not report the move and publish of g1/c:\n%s", out)
	}
	if strings.Contains(out, "no agent slot is free") {
		t.Errorf("the move waited for a second agent slot:\n%s", out)
	}
}

// TestRunAutoPublishMoveHandsTheSlotOnlyToItsOwnTask is not parallel: it sets runMoveHook,
// which every run reads. Two tasks of one goal both need the resolver to move onto main, with
// one agent slot: the move runTask makes for c1 resolves c1 in c1's slot and leaves c2,
// whose own move failed earlier, to the next merge check instead of waiting for a slot.
func TestRunAutoPublishMoveHandsTheSlotOnlyToItsOwnTask(t *testing.T) {
	t.Cleanup(func() { runMoveHook = nil }) // after the run ended (cleanups run last first)
	runMoveHook = func(id string) error {
		if id == "g1/c2" {
			return errors.New("injected move failure")
		}
		return nil
	}
	g := newGates(t)
	log := filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c1": {"implementer": [{"shell": ` + rmrShell(t, log, "", "") + `, ` + done + `, "files": {"c1.txt": "x\n"}}],
            "verifier": [` + verdict + `, ` + verdict + `],
            "resolver": [{"shell": ` + rmrShell(t, log, "", "") + `, "output": {"summary": "kept both sides", "resolved": ["c1.txt"]}, "files": {"c1.txt": "resolved\n"}}]},
  "g1/c2": {"implementer": [{"shell": ` + rmrShell(t, log, "", "") + `, ` + done + `, "files": {"c2.txt": "x\n"}}],
            "verifier": [` + verdict + `]}
}}`
	root := schedRepoCfg(t, script, "max_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	path := filepath.Join(root, ".mill", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `publish = "manual"`, `publish = "auto"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and children",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c1", file: "c1.txt", barrier: "g1-c1", deps: []string{"p"}},
		schedTask{id: "c2", file: "c2.txt", barrier: "g1-c2", deps: []string{"p"}}))
	bare := addRemote(t, root)
	s := openTestStore(t, root)
	r, parked := ramStart(t, root, g, s)

	// p lands together with commits that conflict with both children (with different hunks, so
	// git rerere does not replay c1's resolution on c2).
	waitHeld(t, s, r, "g1/c1", "g1/c2")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	f := forge(t, bare)
	gitC(t, f, "pull", "-q", "--ff-only", "origin", "main")
	forgeCommit(t, f, "c1.txt", "forge\n", "conflicting c1.txt")
	forgeCommit(t, f, "c2.txt", "forge two\n", "conflicting c2.txt")
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "the merge timer to park", parked.Load)

	// c2 ends verified first; its move fails, so it stays queued on mill/g1/p.
	c2head, _ := rmrHead(t, s, "g1/c2")
	g.release(t, "g1-c2")
	want := "g1/c2: moving it onto main failed: injected move failure"
	waitSched(t, r, "c2's failed move to be reported", func() bool { return strings.Contains(r.stdout.String(), want) })

	c1head, _ := rmrHead(t, s, "g1/c1")
	g.release(t, "g1-c1")
	waitSched(t, r, "g1/c1 to be moved onto main and published", func() bool {
		st, _ := statusOf(t, s, "g1/c1")
		if st == store.TaskBlocked {
			t.Fatalf("g1/c1 was blocked by the move\n%s", r.stdout)
		}
		h, b := rmrHead(t, s, "g1/c1")
		// The publish is in the store before the run logs it: wait for the line too.
		return st == store.TaskPublished && b == "main" && h != c1head &&
			strings.Contains(r.stdout.String(), "moved g1/c1 onto main; published as review/g1/c1 (draft PR)")
	})
	out := r.stdout.String()
	if !strings.Contains(out, "moved g1/c1 onto main; published as review/g1/c1 (draft PR)") {
		t.Errorf("output does not report the move and publish of g1/c1:\n%s", out)
	}
	if !strings.Contains(out, "g1/c2: skipped: no agent slot is free") {
		t.Errorf("output does not report g1/c2 left for the next merge check:\n%s", out)
	}
	c2, err := s.GetTask(context.Background(), "g1/c2")
	if err != nil {
		t.Fatal(err)
	}
	if c2.Status != store.TaskVerified || !c2.Approved {
		t.Errorf("g1/c2 = %s approved %v (%s), want verified, approved and queued", c2.Status, c2.Approved, c2.Reason)
	}
	if h, b := rmrHead(t, s, "g1/c2"); h != c2head || b != "mill/g1/p" {
		t.Errorf("g1/c2 branch = %s on %s, want unchanged %s on mill/g1/p", h, b, c2head)
	}
	if most, started := rmrMaxConcurrent(t, log); started != 3 || most != 1 {
		t.Errorf("agents started = %d, most at once = %d; want two implementers and c1's resolver, one at a time\n%s", started, most, r.stdout)
	}
}
