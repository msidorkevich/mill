package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// retryHeldRepo is a flakyRetryRepo with a remote and the approved task g1/a, held for a flaky
// gate from the status from; main advanced to tip since.
type retryHeldRepo struct {
	flakyRetryRepo
	bare, tip, from string
	attempts        int   // of g1/a
	seq             int64 // of g1/a's last event
}

func newRetryHeldRepo(t *testing.T, from string) retryHeldRepo {
	t.Helper()
	ctx := context.Background()
	h := retryHeldRepo{flakyRetryRepo: newFlakyRetryRepo(t), from: from}
	h.touch(t, "marker")
	pl := `{"goal": "G", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "a", 1) + `]}`
	if r := run(t, h.root, nil, "plan", "--file", writePlan(t, pl)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, h.root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	h.script(t, flakyRetryFiles("one\n"), flakyRetryPass, "")
	if r := groupBRun(t, h.root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	h.script(t, "", "", "")
	h.bare = addRemote(t, h.root)
	if err := h.s.ApproveTask(ctx, "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	if from == store.TaskPublished {
		if r := run(t, h.root, nil, "review", "approve", "g1/a"); r.code != ExitOK {
			t.Fatalf("review approve: %+v", r)
		}
	}
	br, err := h.s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	d := store.GateFlakyBlockedData{Attempt: 1, Commands: []string{}, Tests: map[string][]string{}, Goals: []string{}, Phase: "sync", Head: br.HeadSHA}
	if err := h.s.HoldFlaky(ctx, "g1/a", from, "the gate was flaky", d); err != nil {
		t.Fatal(err)
	}
	h.tip = commitOnMain(t, h.root, "main.txt", "m\n")
	gitC(t, h.root, "push", "-q", "origin", "main")
	h.attempts = h.countAttempts(t)
	for _, e := range h.events(t) {
		h.seq = e.Seq
	}
	return h
}

func (h retryHeldRepo) touch(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.gateDir, name), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (h retryHeldRepo) countAttempts(t *testing.T) int {
	t.Helper()
	atts, err := h.s.Attempts(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	return len(atts)
}

func (h retryHeldRepo) events(t *testing.T) []store.Event {
	t.Helper()
	evs, err := h.s.TaskEvents(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func (h retryHeldRepo) review(t *testing.T) string {
	t.Helper()
	return remoteRefs(t, h.bare)["refs/heads/review/g1/a"]
}

// want checks g1/a's status, and what holds after every retry of it: its approval stands, it
// was never pending, no agent ran, its branch contains main's tip and nothing claims it.
func (h retryHeldRepo) want(t *testing.T, status string, r result) store.Task {
	t.Helper()
	tk := h.task(t, "g1/a")
	if tk.Status != status || !tk.Approved || tk.ApprovedAttempt != 1 {
		t.Fatalf("g1/a = %s (%s), approved %v of attempt %d; want it %s and approved\n%s%s",
			tk.Status, tk.Reason, tk.Approved, tk.ApprovedAttempt, status, r.stdout, r.stderr)
	}
	for _, e := range h.events(t) {
		var d struct{ Status string }
		if e.Seq <= h.seq || e.Kind != "task-status" {
			continue
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Status == store.TaskPending {
			t.Errorf("g1/a became pending: %s", e.Data)
		}
	}
	if n := h.countAttempts(t); n != h.attempts {
		t.Errorf("g1/a has %d attempts, want %d: an agent ran", n, h.attempts)
	}
	br, err := h.s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, h.root, "merge-base", "--is-ancestor", h.tip, br.Name) // fails the test when it is not
	assertNoClaims(t, h.root)
	return tk
}

// taskRetryThenRun runs `mill task retry id`, which leaves the task as it is with a retry
// request and names `mill run <goal>`, then that run, which applies the request. It returns the
// run's result, its stdout preceded by the retry's.
func taskRetryThenRun(t *testing.T, root, id string) result {
	t.Helper()
	r := run(t, root, nil, "task", "retry", id)
	goal, _ := store.SplitTaskID(id)
	if r.code != ExitOK || !strings.Contains(r.stdout, "start (or join with) `mill run "+goal+"`") {
		t.Fatalf("task retry %s: %+v; want it to name `mill run %s`", id, r, goal)
	}
	wantTaskRetryRequest(t, root, id)
	rr := groupBRun(t, root, "run", goal)
	rr.stdout = r.stdout + rr.stdout
	return rr
}

// wantTaskRetryRequest fails the test unless a retry request of task id is pending.
func wantTaskRetryRequest(t *testing.T, root, id string) {
	t.Helper()
	_, _, s, err := openProject(context.Background(), Env{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	reqs, err := s.RetryRequests(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range reqs {
		if q.TaskID == id {
			return
		}
	}
	t.Fatalf("retry requests = %+v; want one of task %s", reqs, id)
}

// retryHeldEach runs test for each status a task is held from and each way of retrying it,
// with the exit code of a retry that leaves it blocked.
func retryHeldEach(t *testing.T, test func(t *testing.T, h retryHeldRepo, retry func() result, blocked int)) {
	for _, from := range []string{store.TaskVerified, store.TaskPublished} {
		for _, w := range []struct {
			args    []string
			blocked int
		}{
			{[]string{"task", "retry", "g1/a"}, ExitNotVerified},
			{[]string{"run", "g1", "--retry-blocked"}, ExitNotVerified},
		} {
			t.Run(from+" "+strings.Join(w.args, " "), func(t *testing.T) {
				t.Parallel()
				h := newRetryHeldRepo(t, from)
				retry := func() result { return groupBRun(t, h.root, w.args...) }
				if w.args[0] == "task" {
					retry = func() result { return taskRetryThenRun(t, h.root, "g1/a") }
				}
				test(t, h, retry, w.blocked)
			})
		}
	}
}

func TestTaskRetryHeldGetsItsStatusBackWhenTheGatePasses(t *testing.T) {
	t.Parallel()
	retryHeldEach(t, func(t *testing.T, h retryHeldRepo, retry func() result, _ int) {
		before := h.review(t)
		r := retry()
		h.want(t, h.from, r)
		if r.code != ExitOK || !strings.Contains(r.stdout, "g1/a") || !strings.Contains(r.stdout, h.from+" again: its gate passed") {
			t.Errorf("retry: %+v", r)
		}
		after := h.review(t)
		if h.from == store.TaskVerified {
			if after != "" {
				t.Errorf("a verified task was published at %s", after)
			}
			return
		}
		if after == before || before == "" {
			t.Fatalf("review/g1/a = %q, was %q; want it re-published", after, before)
		}
		gitC(t, h.bare, "merge-base", "--is-ancestor", h.tip, after)
	})
}

func TestTaskRetryHeldIsHeldAgainOnTheSameGoalWhileTheGateIsFlaky(t *testing.T) {
	t.Parallel()
	retryHeldEach(t, func(t *testing.T, h retryHeldRepo, retry func() result, blocked int) {
		before := h.review(t)
		for range 2 {
			h.remove(t, "marker")
			r := retry()
			tk := h.want(t, store.TaskBlocked, r)
			if r.code != blocked {
				t.Errorf("exit code %d, want %d", r.code, blocked)
			}
			if !strings.Contains(r.stdout+r.stderr, "its fix is proposed as g2;") {
				t.Errorf("output does not name g2: %+v", r)
			}
			br, err := h.s.GetBranch(context.Background(), "g1/a")
			if err != nil || !br.FlakyAtHead() || tk.RestackBlockedFrom != h.from || !strings.Contains(tk.Reason, "its fix is proposed as g2;") {
				t.Fatalf("g1/a is blocked from %q (%s), flaky at head %v, %v; want it held naming g2", tk.RestackBlockedFrom, tk.Reason, br.FlakyAtHead(), err)
			}
		}
		if goals, err := h.s.ListGoals(context.Background()); err != nil || len(goals) != 2 {
			t.Errorf("goals = %+v, %v; want g1 and its fix g2", goals, err)
		}
		if h.review(t) != before {
			t.Error("a held task was re-published")
		}
		r := retry()
		h.want(t, h.from, r)
	})
}

func TestTaskRetryHeldIsBlockedWithTheFailureWhenTheGateFailsTwice(t *testing.T) {
	t.Parallel()
	retryHeldEach(t, func(t *testing.T, h retryHeldRepo, retry func() result, blocked int) {
		h.touch(t, "real")
		r := retry()
		tk := h.want(t, store.TaskBlocked, r)
		if r.code != blocked || !strings.Contains(r.stdout+r.stderr, "gate.sh") {
			t.Errorf("retry: %+v", r)
		}
		if !strings.Contains(tk.Reason, "gate failed") || !strings.Contains(tk.Reason, "gate.sh") {
			t.Errorf("reason = %q, want the gate's failure", tk.Reason)
		}
	})
}

// TestTaskRetryHeldRunsNoGateInTheCaller retries a held task whose gate would never end: the
// retry returns with the task held as before at the same head, and the run it names applies it.
func TestTaskRetryHeldRunsNoGateInTheCaller(t *testing.T) {
	t.Parallel()
	for _, from := range []string{store.TaskVerified, store.TaskPublished} {
		t.Run(from, func(t *testing.T) {
			t.Parallel()
			h := newRetryHeldRepo(t, from)
			ctx := context.Background()
			held := h.task(t, "g1/a")
			before, err := h.s.GetBranch(ctx, "g1/a")
			if err != nil {
				t.Fatal(err)
			}
			script, ran := filepath.Join(h.gateDir, "gate.sh"), filepath.Join(h.gateDir, "ran")
			src, err := os.ReadFile(script)
			if err != nil {
				t.Fatal(err)
			}
			// A gate run by the caller would never end.
			if err := os.WriteFile(script, []byte("touch '"+ran+"'\nexec tail -f /dev/null\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			r := run(t, h.root, nil, "task", "retry", "g1/a")
			tk := h.task(t, "g1/a")
			br, err := h.s.GetBranch(ctx, "g1/a")
			if err != nil {
				t.Fatal(err)
			}
			if r.code != ExitOK || tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != from || tk.Reason != held.Reason || br.HeadSHA != before.HeadSHA {
				t.Fatalf("task retry: %+v; g1/a is %s from %q (%s), head %s (was %s); want it held as before", r, tk.Status, tk.RestackBlockedFrom, tk.Reason, br.HeadSHA, before.HeadSHA)
			}
			if _, err := os.Stat(ran); !os.IsNotExist(err) {
				t.Fatalf("the gate ran in the caller (%v)", err)
			}
			wantTaskRetryRequest(t, h.root, "g1/a")
			if err := os.WriteFile(script, src, 0o644); err != nil {
				t.Fatal(err)
			}
			r = groupBRun(t, h.root, "run", "g1")
			h.want(t, from, r)
			if r.code != ExitOK {
				t.Errorf("run after the retry: %+v", r)
			}
		})
	}
}

func TestTaskRetryHeldStaysHeldWhenItsStatusCannotBeRestored(t *testing.T) {
	t.Parallel()
	h := newRetryHeldRepo(t, store.TaskVerified)
	ctx := context.Background()
	held := h.task(t, "g1/a")
	paths, cfg, s, err := openProject(ctx, Env{Dir: h.root})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rv, err := newMoveResolver(Env{Dir: h.root}, "task retry", paths, cfg, s, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Host.Kind = "no-such-host" // the branch moves, then its gate cannot start
	if err := reprepareTask(ctx, Env{Dir: h.root, Stdout: io.Discard, Stderr: io.Discard}, s, cfg, paths, rv, held); err == nil {
		t.Fatal("reprepareTask succeeded without a host")
	}
	h.want(t, store.TaskBlocked, result{})
	r := taskRetryThenRun(t, h.root, "g1/a")
	h.want(t, h.from, r)
}

func TestTaskRetryOfARestackBlockNotHeldPutsItBackToPending(t *testing.T) {
	t.Parallel()
	h := newRetryHeldRepo(t, store.TaskVerified)
	br, err := h.s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	// Its gate passed outright since: it is blocked by a conflict only.
	if err := h.s.SetBranchGate(context.Background(), "g1/a", br.HeadSHA); err != nil {
		t.Fatal(err)
	}
	r := run(t, h.root, nil, "task", "retry", "g1/a")
	if tk := h.task(t, "g1/a"); r.code != ExitOK || !strings.Contains(r.stdout, "back to pending") || tk.Status != store.TaskPending || tk.Approved {
		t.Errorf("task retry: %+v; g1/a = %s, approved %v", r, tk.Status, tk.Approved)
	}
}
