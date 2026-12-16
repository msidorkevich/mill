package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

const (
	rarDone = `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	rarPass = `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
)

// rarRepo makes a repo with publish = "auto", the given fake script and parallelism config lines.
func rarRepo(t *testing.T, script, parallel string) string {
	t.Helper()
	root := schedRepoCfg(t, script, parallel)
	path := filepath.Join(root, ".mill", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `publish = "manual"`, `publish = "auto"`, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// rarConflictRun runs g1, whose only task a writes a.txt, with one agent slot, and pushes a
// conflicting a.txt to main while a is in its gate, so a verifies and its publish conflicts.
// resolver is the fake step of a's resolver. It waits for the run to end and returns its exit
// code. The implementer logs to log (rmrShell).
func rarConflictRun(t *testing.T, log, resolver string) (root, bare string, r *asyncRun, code int) {
	t.Helper()
	g := newGates(t)
	root = rarRepo(t, `{"tasks": {"g1/a": {
  "implementer": [{"shell": `+rmrShell(t, log, "", "")+`, `+rarDone+`, "files": {"a.txt": "x\n"}}],
  "verifier": [`+rarPass+`, `+rarPass+`],
  "resolver": [`+resolver+`]}}}`, "max_parallel = 1\nmax_parallel_gates = 1\nmax_in_flight = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Conflict", schedTask{id: "a", file: "a.txt", barrier: "g1-a"}))
	bare = addRemote(t, root)
	s := openTestStore(t, root)
	r = startRun(t, root, g)
	waitHeld(t, s, r, "g1/a")
	f := forge(t, bare)
	forgeCommit(t, f, "a.txt", "forge\n", "conflicting a.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	g.release(t, "g1-a")
	select {
	case code = <-r.done:
		r.done <- code // for the cleanup of startRun
	case <-time.After(schedHangLimit):
		t.Fatalf("the run did not end\nstdout: %s\nstderr: %s", r.stdout, r.stderr)
	}
	return root, bare, r, code
}

func TestRunAutoPublishResolvesBaseConflictInTheTasksSlot(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "agents")
	root, bare, r, code := rarConflictRun(t, log, `{"shell": `+rmrShell(t, log, "", "")+
		`, "output": {"summary": "kept both sides", "resolved": ["a.txt"]}, "files": {"a.txt": "resolved\n"}}`)
	if code != ExitOK {
		t.Errorf("exit code = %d, want %d", code, ExitOK)
	}
	s := openTestStore(t, root)
	a, err := s.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.TaskPublished {
		t.Fatalf("g1/a = %s (%s), want published\n%s", a.Status, a.Reason, r.stdout)
	}
	if got := gitC(t, bare, "show", "refs/heads/review/g1/a:a.txt"); strings.TrimSpace(got) != "resolved" {
		t.Errorf("published a.txt = %q, want the resolution", got)
	}
	if gitC(t, bare, "merge-base", "main", "review/g1/a") != gitC(t, bare, "rev-parse", "main") {
		t.Error("published g1/a does not hold the forge's main")
	}
	out := r.stdout.String()
	if !strings.Contains(out, "moved g1/a onto main; published as review/g1/a (draft PR)") {
		t.Errorf("output does not report the move and publish of g1/a:\n%s", out)
	}
	if strings.Contains(out, "\npublished g1/a as") {
		t.Errorf("output reports the publish of g1/a twice:\n%s", out)
	}
	if most, started := rmrMaxConcurrent(t, log); started != 2 || most != 1 {
		t.Errorf("agents started = %d, most at once = %d; want the implementer and the resolver, one at a time\n%s", started, most, out)
	}
}

func TestRunAutoPublishFailedResolutionBlocksTheTask(t *testing.T) {
	t.Parallel()
	// The resolver leaves a.txt in conflict.
	root, bare, r, code := rarConflictRun(t, filepath.Join(t.TempDir(), "agents"),
		`{"output": {"summary": "could not", "resolved": []}}`)
	if code != ExitNotVerified {
		t.Errorf("exit code = %d, want %d", code, ExitNotVerified)
	}
	s := openTestStore(t, root)
	a, err := s.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if a.Status != store.TaskBlocked || !strings.Contains(a.Reason, "resolver") || a.PublishBlocked != 1 {
		t.Fatalf("g1/a = %s (%q) publish blocked %d, want a publish block with the resolver's failure\n%s", a.Status, a.Reason, a.PublishBlocked, r.stdout)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/a"]; ok {
		t.Error("g1/a was published although its resolution failed")
	}
	if want := "Blocked: g1/a blocked (" + a.Reason + ")"; !strings.Contains(r.stdout.String(), want) {
		t.Errorf("the run's outcome lacks %q:\n%s", want, r.stdout)
	}
}

// rarQueueOnMain puts the verified task id on the tip of main, as a merge check does once its
// dependency dep landed, and records dep as landed. The task is blocked, so that no drain
// takes it, until rarUnblock.
func rarQueueOnMain(t *testing.T, root string, s *store.Store, id, dep string) {
	t.Helper()
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, dep, store.TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	b, err := s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	main := gitC(t, root, "rev-parse", "main")
	gitC(t, b.Worktree, "rebase", "-q", "--onto", main, b.StartSHA)
	b.Base, b.BaseSHA, b.StartSHA, b.HeadSHA = "main", main, main, gitC(t, b.Worktree, "rev-parse", "HEAD")
	if err := s.SaveBranch(ctx, b); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, "", "held by the test"); err != nil {
		t.Fatal(err)
	}
}

// rarUnblock makes the task rarQueueOnMain blocked verified and approved: queued.
func rarUnblock(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	n, err := s.MaxAttemptN(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskVerified, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, id, n); err != nil {
		t.Fatal(err)
	}
}

// p <- y <- x: y landed, x is queued on main and conflicts with it, and p, sent back, runs
// again. The drain after p holds p's slot only: x stays queued until a merge check, which
// takes a free slot, resolves it.
func TestRunAutoPublishLeavesConflictingDependentToTheNextMergeCheck(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root := rarRepo(t, schedScript(map[string]string{"g1/p": "p.txt", "g1/y": "y.txt", "g1/x": "x.txt"}),
		"max_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	approvePlan(t, root, "g1", schedPlan(t, g, "Chain",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "y", file: "y.txt", deps: []string{"p"}},
		schedTask{id: "x", file: "x.txt", deps: []string{"y"}}))
	// Without a remote every task ends verified and queued.
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	if r := run(t, root, nil, "review", "changes", "g1/p", "-m", "Change p."); r.code != ExitOK {
		t.Fatalf("changes: %+v", r)
	}
	s := openTestStore(t, root)
	rarQueueOnMain(t, root, s, "g1/x", "g1/y")
	bare := addRemote(t, root)
	// q's gate keeps the scheduler busy, so only the merge timer runs keeper passes.
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	log := filepath.Join(t.TempDir(), "resolver")
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "p2\n"}`) + `,
  "g2/q": ` + taskSteps(`{"q.txt": "q\n"}`) + `,
  "g1/x": {"resolver": [{"shell": ` + rmrShell(t, log, "", "") + `, "output": {"summary": "kept both sides", "resolved": ["x.txt"]}, "files": {"x.txt": "resolved\n"}}],
           "verifier": [` + rarPass + `]}
}}`
	script = strings.Replace(script, `"implementer": [{`, `"implementer": [{"shell": `+rmrShell(t, filepath.Join(t.TempDir(), "p"), g.dir, "g1-p")+`, `, 1)
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}

	// The first merge check runs at once; the later ones only after checks is closed.
	parked, checks := make(chan struct{}, 1), make(chan struct{})
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		select {
		case parked <- struct{}{}:
		default:
		}
		select {
		case <-checks:
			return rwSleep(ctx)
		case <-ctx.Done():
			return false
		}
	})
	waitSched(t, r, "the merge timer to park", func() bool { return len(parked) == 1 })
	f := forge(t, bare)
	forgeCommit(t, f, "x.txt", "forge\n", "conflicting x.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	rarUnblock(t, s, "g1/x")
	g.release(t, "g1-p")

	want := "queued g1/x; conflicts with the base branch and waits for a free agent slot (max_parallel) to resolve it"
	waitSched(t, r, "g1/x to be left queued", func() bool { return strings.Contains(r.stdout.String(), want) })
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	x, err := s.GetTask(context.Background(), "g1/x")
	if err != nil {
		t.Fatal(err)
	}
	if x.Status != store.TaskVerified || !x.Approved {
		t.Errorf("g1/x = %s approved %v (%s), want verified, approved and queued", x.Status, x.Approved, x.Reason)
	}
	if _, started := rmrMaxConcurrent(t, log); started != 0 {
		t.Errorf("the drain of g1/p ran the resolver of g1/x\n%s", r.stdout)
	}

	close(checks)
	waitStatus(t, s, r, "g1/x", store.TaskPublished)
	if got := gitC(t, bare, "show", "refs/heads/review/g1/x:x.txt"); strings.TrimSpace(got) != "resolved" {
		t.Errorf("published x.txt = %q, want the resolution", got)
	}
}
