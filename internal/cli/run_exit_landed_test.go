package cli

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// exitLandedStart starts `mill run g2` with an injected clock, millisecond polls and keep waits.
func exitLandedStart(t *testing.T, ctx context.Context, root string, watch bool) (*blockedUpBuffer, <-chan result, testenv.End) {
	t.Helper()
	out, errb := &blockedUpBuffer{}, &blockedUpBuffer{}
	var mu sync.Mutex
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	env := Env{Stdout: out, Stderr: errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		Now: func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			now = now.Add(time.Second)
			return now
		},
		KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: watch}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("stdout:\n%s\nstderr:\n%s", out.String(), errb.String())
		}
	})
	done, end := swuGo("mill run returned", func() result {
		code := Run(ctx, env, []string{"run", "g2"})
		return result{code: code, stdout: out.String(), stderr: errb.String()}
	})
	return out, done, end
}

func TestRunExitsZeroWhenBlockedGoalLandsLater(t *testing.T) {
	t.Parallel()
	root, bare, gate := blockedUpRepo(t, "")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	out, done, end := exitLandedStart(t, ctx, root, true)

	testenv.EventuallyUntil(t, "the run says it waits for the operator", func() bool {
		return strings.Contains(out.String(), blockedUpWaitLine)
	}, end)
	s := openTestStore(t, root)
	if err := os.WriteFile(gate, []byte("go\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RequestRetry(context.Background(), "g2"); err != nil {
		t.Fatal(err)
	}
	testenv.EventuallyUntil(t, "the run publishes the retried task", func() bool {
		st := blockedUpTask(t, s, "g2/a")
		return st == store.TaskPublished || st == store.TaskCIGreen || st == store.TaskMergeable
	}, end)
	mergeReview(t, forge(t, bare), "g2/a")
	r := testenv.Receive(t, "the run's end after its goal landed", done)
	for _, want := range []string{"Blocked:", "Landed: g2"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if r.code != ExitOK {
		t.Fatalf("run = %d, want %d (the goal landed): %+v", r.code, ExitOK, r)
	}
}

func TestRunExitsNotVerifiedWhenGoalStaysBlocked(t *testing.T) {
	t.Parallel()
	root, _, _ := blockedUpRepo(t, "")
	_, done, _ := exitLandedStart(t, testenv.HangContext(t), root, false)
	r := testenv.Receive(t, "the run's end", done)
	if r.code != ExitNotVerified {
		t.Fatalf("run = %d, want %d (the goal is still blocked): %+v", r.code, ExitNotVerified, r)
	}
	if !strings.Contains(r.stdout, "Blocked:") {
		t.Errorf("output lacks the Blocked line:\n%s", r.stdout)
	}
}
