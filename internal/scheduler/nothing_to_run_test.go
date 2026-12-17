package scheduler

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// nothingToRunBlock blocks task id for reason, from whatever status it has.
func nothingToRunBlock(t *testing.T, s *store.Store, id, reason string) {
	t.Helper()
	nothingToRunSet(t, s, id, store.TaskBlocked, reason)
}

// nothingToRunSet runs task id and ends it with status and reason.
func nothingToRunSet(t *testing.T, s *store.Store, id, status, reason string) {
	t.Helper()
	storetest.SetStatus(t, s, id, store.TaskRunning)
	if err := s.SetTaskStatus(context.Background(), id, status, "", reason); err != nil {
		t.Fatal(err)
	}
}

// nothingToRunLine is the line NothingToRun gives for goal g, "" when it finds work.
func nothingToRunLine(t *testing.T, s *store.Store, g string) string {
	t.Helper()
	stop, err := NothingToRun(context.Background(), s, g)
	if err != nil {
		t.Fatal(err)
	}
	if stop == nil {
		return ""
	}
	return stop.Line("retry it")
}

// nothingToRunWant fails unless the line for goal g is want, and a run of the goal starts
// nothing exactly when there is one.
func nothingToRunWant(t *testing.T, s *store.Store, g, want string) {
	t.Helper()
	if got := nothingToRunLine(t, s, g); got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
	f := newFake(s)
	sch := &Scheduler{Store: s, MaxParallel: 2, RunTask: f.run, Sleep: pollSleep}
	waitAll(t, runAll(context.Background(), sch, RunOptions{Goal: g}))
	if started := len(f.seen) > 0; started != (want == "") {
		t.Errorf("a run started %v, but the line is %q", f.seen, want)
	}
}

func TestNothingToRunNamesTheBlockedTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	storetest.SetStatus(t, s, g+"/a", store.TaskVerified)
	nothingToRunBlock(t, s, g+"/b", "budget used up")
	nothingToRunWant(t, s, g, "nothing to run: g1/b is blocked (budget used up); retry it")
}

func TestNothingToRunNamesTheFirstBlockedTaskOthersWaitFor(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a", deps: []string{"b"}}, task{id: "b"}, task{id: "c"}, task{id: "d", deps: []string{"a"}})
	nothingToRunBlock(t, s, g+"/b", "")
	nothingToRunBlock(t, s, g+"/c", "later")
	nothingToRunWant(t, s, g, "nothing to run: g1/b is blocked; retry it")
}

func TestNothingToRunNamesTheFailedTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	nothingToRunSet(t, s, g+"/a", store.TaskFailed, "no plan")
	nothingToRunWant(t, s, g, "nothing to run: g1/a is failed (no plan); retry it")
}

func TestNothingToRunReopensARejectedOrHeldTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// c, on hold, comes before the rejected a it depends on.
	s, g := newGoal(t, task{id: "c", deps: []string{"a"}}, task{id: "a"}, task{id: "b"})
	storetest.SetStatus(t, s, g+"/b", store.TaskVerified)
	storetest.SetStatus(t, s, g+"/a", store.TaskVerified)
	if _, err := s.RejectTask(ctx, store.NewClaimer("test"), g+"/a", "wrong idea"); err != nil {
		t.Fatal(err)
	}
	got := nothingToRunLine(t, s, g)
	if !strings.HasPrefix(got, "nothing to run: g1/c is blocked (") || !strings.HasSuffix(got, "; reopen it with `mill review reopen g1/a`") {
		t.Errorf("line = %q, want the held task and how to reopen the rejected one", got)
	}
	// A task that can be retried goes first.
	nothingToRunBlock(t, s, g+"/b", "no luck")
	nothingToRunWant(t, s, g, "nothing to run: g1/b is blocked (no luck); retry it")
}

func TestNothingToRunIsSilentWithAStartableTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"}, task{id: "c", deps: []string{"b"}})
	nothingToRunBlock(t, s, g+"/a", "x")
	storetest.SetStatus(t, s, g+"/b", store.TaskLanded)
	nothingToRunWant(t, s, g, "")
}

func TestNothingToRunIsSilentWithARunningTask(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	nothingToRunBlock(t, s, g+"/a", "x")
	storetest.SetStatus(t, s, g+"/b", store.TaskRunning)
	if got := nothingToRunLine(t, s, g); got != "" {
		t.Errorf("line = %q, want none", got)
	}
}

func TestNothingToRunIsSilentWithARetryRequest(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	nothingToRunBlock(t, s, g+"/a", "x")
	if _, err := s.RequestRetry(context.Background(), "g9"); err != nil {
		t.Fatal(err)
	}
	if got := nothingToRunLine(t, s, g); got == "" {
		t.Error("the retry request of another goal counts")
	}
	if _, err := s.RequestRetry(context.Background(), g); err != nil {
		t.Fatal(err)
	}
	nothingToRunWant(t, s, g, "")
}

func TestNothingToRunLeavesARestackBlockToTheWatchOfTheGoal(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"}, task{id: "b"})
	retryHeldTask(t, s, g+"/a") // held for a flaky gate
	storetest.SetStatus(t, s, g+"/b", store.TaskVerified)
	if got := nothingToRunLine(t, s, g); got != "nothing to run: g1/a is blocked (flaky); retry it" {
		t.Errorf("unwatched: line = %q, want the held task", got)
	}
	storetest.SetStatus(t, s, g+"/b", store.TaskPublished)
	if got := nothingToRunLine(t, s, g); got != "" {
		t.Errorf("watched: line = %q, want none: the watch restacks the task", got)
	}
}

func TestNothingToRunCountsCIGreenAndCIRedAsPublished(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"}, task{id: "b"})
			retryHeldTask(t, s, g+"/a") // held for a flaky gate
			storetest.SetStatus(t, s, g+"/b", status)
			if got := nothingToRunLine(t, s, g); got != "" {
				t.Errorf("line = %q, want none: the watch restacks the task", got)
			}
		})
	}
}

func TestNothingToRunIsSilentOnADraftOrFinishedGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, g := newGoal(t, task{id: "a"})
	storetest.SetStatus(t, s, g+"/a", store.TaskVerified)
	if err := s.SetGoalStatus(ctx, g, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	draft, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{g, draft.ID} {
		if got := nothingToRunLine(t, s, id); got != "" {
			t.Errorf("%s: line = %q, want none", id, got)
		}
	}
}

func TestNothingToRunNamesTheBlockedTaskOfADoneGoal(t *testing.T) {
	t.Parallel()
	s, g := newGoal(t, task{id: "a"})
	nothingToRunBlock(t, s, g+"/a", "x")
	if err := s.SetGoalStatus(context.Background(), g, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	nothingToRunWant(t, s, g, "nothing to run: g1/a is blocked (x); retry it")
}

func TestNothingToRunUnknownGoalFails(t *testing.T) {
	t.Parallel()
	s, _ := newGoal(t, task{id: "a"})
	if _, err := NothingToRun(context.Background(), s, "g9"); err == nil {
		t.Error("no error for an unknown goal")
	}
}

func TestNothingToRunReasonIsOneShortLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ reason, want string }{
		{"", ""},
		{"\n first line \r\nsecond", "first line"},
		{strings.Repeat("é", 80), strings.Repeat("é", 80)},
		{strings.Repeat("日", 81), strings.Repeat("日", 79) + "…"},
	} {
		got := shortReason(tc.reason)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("shortReason(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
}
