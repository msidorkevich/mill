package cli

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// retryDonePlan has two independent tasks, a and b.
const retryDonePlan = `{
  "goal": "Retry when done",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": [], "size": "S"}
  ]
}`

// TestRunAppliesRetryRequestWhenAllVerified runs `mill run g2` until every task of g2 is
// verified and published, so the run only keeps the goal (keeper passes on a millisecond
// interval). A task of g2 then blocks and the operator requests a retry of g2, and of g1,
// which the run does not cover: the run consumes the request of g2 and runs g2/b again, and
// leaves the request of g1.
func TestRunAppliesRetryRequestWhenAllVerified(t *testing.T) {
	t.Parallel()
	bSteps := `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}},
	                            {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b2\n"}}],
	            "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
	                         {"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `, "g2/b": ` + bSteps + `}}`
	root := goalRepo(t, script, "publish = \"auto\"\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, retryDonePlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	addRemote(t, root)
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := blockedUpStart(t, ctx, root, true)

	s := openTestStore(t, root)
	published := func(id string) bool {
		st := blockedUpTask(t, s, id)
		return st == store.TaskPublished || st == store.TaskCIGreen || st == store.TaskMergeable
	}
	testenv.EventuallyUntil(t, "every task of g2 is verified and published", func() bool {
		return published("g2/a") && published("g2/b")
	}, end)
	// The summary is printed once the scheduler returned: from then on only the watch reads
	// the retry requests.
	testenv.EventuallyUntil(t, "the run keeps g2 after its scheduler ended", func() bool {
		o := out.String()
		return strings.Contains(o, "Watching g2") && strings.Contains(o, "Done: all tasks are published")
	}, end)
	if c := attemptCount(t, s, "g2/b"); c != 1 {
		t.Fatalf("g2/b has %d attempts before the retry, want 1", c)
	}

	bg := context.Background()
	if err := s.SetTaskStatus(bg, "g2/b", store.TaskBlocked, store.PhaseGate, "check failed"); err != nil {
		t.Fatal(err)
	}
	other, err := s.RequestRetry(bg, "g1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestRetry(bg, "g2"); err != nil {
		t.Fatal(err)
	}

	testenv.EventuallyUntil(t, "the run consumes the retry request of g2", func() bool {
		reqs, err := s.RetryRequests(bg)
		if err != nil {
			t.Fatal(err)
		}
		return !slices.ContainsFunc(reqs, func(r store.RetryRequest) bool { return r.GoalID == "g2" })
	}, end)
	testenv.EventuallyUntil(t, "the retried g2/b runs again and is verified", func() bool {
		st := blockedUpTask(t, s, "g2/b")
		return attemptCount(t, s, "g2/b") == 2 && (st == store.TaskVerified || published("g2/b"))
	}, end)
	reqs, err := s.RetryRequests(bg)
	if err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 1 || reqs[0].ID != other.ID {
		t.Errorf("retry requests = %+v, want only the request of g1 (%d)", reqs, other.ID)
	}
	if !strings.Contains(out.String(), "Retry requested for goal g2") {
		t.Errorf("output lacks the retry line:\n%s", out.String())
	}
	cancel()
	if r := testenv.Receive(t, "the run's end after the cancel", done); r.code == ExitError {
		t.Fatalf("run: %+v", r)
	}
}

// attemptCount counts the implementer runs of task id: one per attempt.
func attemptCount(t *testing.T, s *store.Store, id string) int {
	t.Helper()
	as, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range as {
		if a.Role == "implementer" {
			n++
		}
	}
	return n
}
