//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cvgImplementer is an implementer step that runs shell (none when "") and then writes files.
func cvgImplementer(shell string, files map[string]string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"summary": "s", "files_changed": [], "notes": ""}`), Shell: shell, Files: files}
}

// cvgVerifier is a verifier step with the given verdict and findings (a JSON array).
func cvgVerifier(verdict, findings string) runner.Step {
	return runner.Step{Output: json.RawMessage(`{"verdict": "` + verdict + `", "summary": "ok", "findings": ` + findings + `}`)}
}

// cvgScript is the fake script file with the given scripts per task.
func cvgScript(t *testing.T, tasks map[string]runner.Script) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"tasks": tasks})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// cvgReached is a shell line that records that an agent got to name, and cvgWaitReached waits
// for it.
func cvgReached(g *gates, name string) string {
	return ": > " + testenv.Quote(filepath.Join(g.dir, name)) + " || exit 1; "
}

func cvgWaitReached(t *testing.T, r *asyncRun, g *gates, name string) {
	t.Helper()
	waitSched(t, r, "an agent to reach "+name, func() bool {
		_, err := os.Stat(filepath.Join(g.dir, name))
		return err == nil
	})
}

// cvgFinish waits for the run to return and fails the test unless it exits 0.
func cvgFinish(t *testing.T, r *asyncRun) {
	t.Helper()
	code := testenv.ReceiveUntil(t, "the exit code of mill run", r.done, r.ended())
	r.done <- code // for the cleanup of startRun
	if code != ExitOK {
		t.Fatalf("run: code %d\nstdout: %s\nstderr: %s", code, r.stdout, r.stderr)
	}
}

// cvgEvents returns the data of the events of task id of one kind, oldest first.
func cvgEvents(t *testing.T, s *store.Store, id, kind string) (data []string) {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == kind {
			data = append(data, string(ev.Data))
		}
	}
	return data
}

func TestConvergeRebasesBeforeTheGate(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root := schedRepo(t, cvgScript(t, map[string]runner.Script{"g1/a": {
		runner.RoleImplementer: {cvgImplementer(cvgReached(g, "a-works")+g.hold("a-writes"), map[string]string{"a.txt": "a\n"})},
		runner.RoleVerifier:    {cvgVerifier("pass", "[]")},
	}}), 1)
	// The gate passes only on a tree with both changes.
	plan := schedPlan(t, g, "Rebase", schedTask{id: "a", file: "a.txt"})
	both := strings.Replace(plan, `"test -f a.txt"`, `"test -f a.txt && test -f base.txt"`, 1)
	if both == plan {
		t.Fatalf("the plan has no check to extend:\n%s", plan)
	}
	approvePlan(t, root, "g1", both)
	s := openTestStore(t, root)
	r := startRun(t, root, g)

	// The task has its branch and its implementer works: only now the base gets base.txt.
	cvgWaitReached(t, r, g, "a-works")
	if err := os.WriteFile(filepath.Join(root, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tip, err := gitx.CommitAll(context.Background(), root, "base moves")
	if err != nil {
		t.Fatal(err)
	}
	g.release(t, "a-writes")
	cvgFinish(t, r)

	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskVerified {
		t.Errorf("g1/a = %s, want verified\n%s", st, r.stdout)
	}
	if n := implementerAttempts(t, s, "g1/a"); n != 1 {
		t.Errorf("g1/a has %d implementer attempts, want 1", n)
	}
	evs := cvgEvents(t, s, "g1/a", "task-rebased")
	if len(evs) != 1 || !strings.Contains(evs[0], tip) {
		t.Errorf("task-rebased events = %v, want one onto %s", evs, tip)
	}
}

func TestConvergeNonBlockingFindingIsAFollowUp(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root := schedRepo(t, cvgScript(t, map[string]runner.Script{"g1/a": {
		runner.RoleImplementer: {cvgImplementer("", map[string]string{"a.txt": "a\n"})},
		runner.RoleVerifier:    {cvgVerifier("fail", `[{"file": "a.txt", "line": 1, "issue": "a clearer name would help", "blocking": false}]`)},
	}}), 1)
	approvePlan(t, root, "g1", schedPlan(t, g, "Follow-up", schedTask{id: "a", file: "a.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}

	s := openTestStore(t, root)
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskVerified {
		t.Errorf("g1/a = %s, want verified", st)
	}
	if n := implementerAttempts(t, s, "g1/a"); n != 1 {
		t.Errorf("g1/a has %d implementer attempts, want 1", n)
	}
	show := run(t, root, nil, "goal", "show", "g1")
	if want := gsfHeader + "  a  a.txt:1: a clearer name would help\n"; show.code != ExitOK || !strings.Contains(show.stdout, want) {
		t.Errorf("goal show does not list the follow-up %q: %+v", want, show)
	}
}

func TestConvergeChildWaitsForSentBackParent(t *testing.T) {
	t.Parallel()
	const reason = "waiting for g1/a to be published again"
	g := newGates(t)
	pass := cvgVerifier("pass", "[]")
	// c depends on a and b. b is held, so c is pending when a is published.
	root := goalRepo(t, cvgScript(t, map[string]runner.Script{
		"g1/a": {
			runner.RoleImplementer: {
				cvgImplementer("", map[string]string{"a.txt": "old\n"}),
				cvgImplementer(cvgReached(g, "a-redone")+g.hold("a-again"), map[string]string{"a.txt": "new\n"}),
			},
			runner.RoleVerifier: {pass, pass},
		},
		"g1/b": {
			runner.RoleImplementer: {cvgImplementer(g.hold("b"), map[string]string{"b.txt": "b\n"})},
			runner.RoleVerifier:    {pass},
		},
		"g1/c": {
			runner.RoleImplementer: {cvgImplementer("", map[string]string{"c.txt": "c\n"})},
			runner.RoleVerifier:    {pass},
		},
	}), `publish = "auto"`)
	bare := addRemote(t, root)
	s := openTestStore(t, root)
	r := startRun(t, root, g)

	waitStatus(t, s, r, "g1/a", store.TaskPublished)
	first := remoteRefs(t, bare)["refs/heads/review/g1/a"]
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskPending {
		t.Fatalf("g1/c = %s before a is sent back, want pending", st)
	}
	// The run keeps its claim on a for a moment after the publish; the command is refused, and
	// changes nothing, until the claim is free.
	waitSched(t, r, "g1/a to be sent back", func() bool {
		rv := run(t, root, nil, "review", "changes", "g1/a", "-m", "redo it")
		if rv.code != ExitOK && !strings.Contains(rv.stderr, "task g1/a is busy: ") {
			t.Fatalf("review changes: %+v", rv)
		}
		return rv.code == ExitOK
	})
	cvgWaitReached(t, r, g, "a-redone")

	// With b published too, a's new attempt, held at its barrier, is all that c waits for.
	g.release(t, "b")
	waitStatus(t, s, r, "g1/b", store.TaskPublished)
	waitSched(t, r, "g1/c to wait for a", func() bool {
		tk, err := s.GetTask(context.Background(), "g1/c")
		if err != nil {
			t.Fatal(err)
		}
		return tk.WaitReason == reason
	})
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskPending {
		t.Errorf("g1/c = %s while a is redone, want pending", st)
	}
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskRunning {
		t.Errorf("g1/a = %s, want its new attempt still running", st)
	}
	if show := run(t, root, nil, "goal", "show", "g1"); show.code != ExitOK || !strings.Contains(show.stdout, reason) {
		t.Errorf("goal show does not say %q: %+v", reason, show)
	}
	if n := implementerAttempts(t, s, "g1/c"); n != 0 {
		t.Errorf("g1/c has %d implementer attempts while a is redone, want 0", n)
	}

	// No command touches c from here on: it starts on its own.
	g.release(t, "a-again")
	cvgFinish(t, r)

	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskPublished {
		t.Errorf("g1/a = %s, want published again\n%s", st, r.stdout)
	}
	if again := remoteRefs(t, bare)["refs/heads/review/g1/a"]; again == first {
		t.Errorf("review/g1/a is still at %s after the redo", first)
	}
	if st, _ := statusOf(t, s, "g1/c"); !store.Done(st) {
		t.Errorf("g1/c = %s, want done\n%s", st, r.stdout)
	}
	if n := implementerAttempts(t, s, "g1/c"); n != 1 {
		t.Errorf("g1/c has %d implementer attempts, want 1", n)
	}
	br, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitC(t, root, "show", br.Name+":a.txt"); strings.TrimSpace(got) != "new" {
		t.Errorf("a.txt on c's branch = %q, want the redo's", got)
	}
	for _, ev := range cvgEvents(t, s, "g1/c", "task-status") {
		if strings.Contains(ev, `"status":"`+store.TaskBlocked+`"`) {
			t.Errorf("g1/c was blocked: %s", ev)
		}
	}
}

func TestConvergeRetryWakesTheRun(t *testing.T) {
	t.Parallel()
	root, gate := rwkRepo(t, "")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := rwkStart(t, ctx, root, "g2")
	s := openTestStore(t, root)

	testenv.EventuallyUntil(t, "the run waits for the operator", func() bool {
		return strings.Contains(out.String(), blockedUpWaitLine)
	}, end)
	if st := blockedUpTask(t, s, "g2/a"); st != store.TaskBlocked {
		t.Fatalf("g2/a = %s, want blocked", st)
	}
	rwkOpenGate(t, gate)
	rwkCommand(t, root, "task", "retry", "g2/a")

	// The run that saw the task block is the one that finishes it and then ends.
	r := testenv.ReceiveUntil(t, "the run's end after the retried task verified", done, end)
	if r.code != ExitOK || !strings.Contains(r.stdout, "goal g2: done") {
		t.Errorf("run: code %d, want %d and goal g2 done:\n%s", r.code, ExitOK, r.stdout)
	}
	if st := blockedUpTask(t, s, "g2/a"); st != store.TaskVerified {
		t.Errorf("g2/a = %s, want verified:\n%s", st, r.stdout)
	}
	if n := implementerAttempts(t, s, "g2/a"); n != 2 {
		t.Errorf("implementer attempts = %d, want 2", n)
	}
}
