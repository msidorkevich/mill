package testenv

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// hangFakeTB has a deadline of its own and records Fatalf instead of failing the real test;
// Fatalf ends the calling goroutine like testing.T.Fatalf does.
type hangFakeTB struct {
	testing.TB
	deadline time.Time
	msg      string
	errs     []string    // what Errorf recorded
	logs     chan string // receives what Logf logs, when set
}

func (f *hangFakeTB) Logf(format string, args ...any) {
	if f.logs != nil {
		f.logs <- fmt.Sprintf(format, args...)
	}
}

func (f *hangFakeTB) Helper() {}

func (f *hangFakeTB) Errorf(format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}

func (f *hangFakeTB) Deadline() (time.Time, bool) { return f.deadline, !f.deadline.IsZero() }

func (f *hangFakeTB) Fatalf(format string, args ...any) {
	f.msg = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// hangPast returns a TB whose deadline has passed, so its waits expire at once.
func hangPast(t *testing.T) *hangFakeTB {
	hangDefaultLimit(t)
	return &hangFakeTB{TB: t, deadline: time.Unix(1, 0)}
}

// hangDefaultLimit keeps a MILL_TEST_HANG_LIMIT of the caller out of the test.
func hangDefaultLimit(t *testing.T) {
	t.Setenv(hangTestLimitEnv, "")
}

// hangRun runs fn on its own goroutine, so a Goexit from hangFakeTB.Fatalf ends only fn.
func hangRun(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}

func TestHangLimitEndsShortlyBeforeTheDeadline(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		left, want time.Duration
	}{
		{10 * time.Minute, 10*time.Minute - 30*time.Second},
		{2 * time.Hour, 2*time.Hour - 30*time.Second},
		{10 * time.Second, 9 * time.Second},
		{time.Millisecond / 2, time.Millisecond},
		{0, time.Millisecond},
		{-time.Hour, time.Millisecond},
	} {
		if got := hangLimitUntil(now.Add(c.left), now); got != c.want {
			t.Errorf("limit with %s left = %s, want %s", c.left, got, c.want)
		}
	}
}

func TestHangTestLimitComesFromTheVariable(t *testing.T) {
	for _, c := range []struct {
		value string
		want  time.Duration
	}{
		{"", 3 * time.Minute},
		{"30s", 30 * time.Second},
		{"5m", 5 * time.Minute},
		{"0", 0},
		{"0s", 0},
	} {
		got, err := hangParseTestLimit(c.value)
		if err != nil || got != c.want {
			t.Errorf("per-test limit of %q = %s, %v, want %s", c.value, got, err, c.want)
		}
	}
	for _, value := range []string{"soon", "5", "-1m"} {
		_, err := hangParseTestLimit(value)
		if err == nil {
			t.Errorf("per-test limit of %q: no error", value)
			continue
		}
		for _, part := range []string{"MILL_TEST_HANG_LIMIT", fmt.Sprintf("%q", value), `"5m"`, `"0"`} {
			if !strings.Contains(err.Error(), part) {
				t.Errorf("error %q of %q does not mention %s", err, value, part)
			}
		}
	}
}

func TestHangLimitIsTheSmallerOfThePerTestLimitAndTheDeadline(t *testing.T) {
	now := time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)
	none := time.Time{}
	for _, c := range []struct {
		name       string
		perTest    time.Duration
		deadline   time.Time
		want       time.Duration
		perTestWon bool
	}{
		{"far deadline", 3 * time.Minute, now.Add(time.Hour), 3 * time.Minute, true},
		{"near deadline", 3 * time.Minute, now.Add(10 * time.Second), 9 * time.Second, false},
		{"override above the default", 10 * time.Minute, now.Add(time.Hour), 10 * time.Minute, true},
		{"deadline nearer than the override", 10 * time.Minute, now.Add(5 * time.Minute), 5*time.Minute - 30*time.Second, false},
		{"tie", 9 * time.Second, now.Add(10 * time.Second), 9 * time.Second, false},
		{"no per-test limit", 0, now.Add(time.Hour), time.Hour - 30*time.Second, false},
		{"no deadline", 3 * time.Minute, none, 3 * time.Minute, true},
		{"no deadline, override above the constant", time.Hour, none, time.Hour, true},
		{"no deadline, no per-test limit", 0, none, HangLimitWithoutDeadline, false},
	} {
		got, perTestWon := hangPickLimit(c.perTest, c.deadline, now)
		if got != c.want || perTestWon != c.perTestWon {
			t.Errorf("%s: limit = %s, per-test won = %v, want %s, %v", c.name, got, perTestWon, c.want, c.perTestWon)
		}
	}
}

func TestHangLimitReadsTheVariable(t *testing.T) {
	// hidden has no Deadline method; none has no deadline; far has one no limit here reaches.
	hidden := struct{ testing.TB }{t}
	none := &hangFakeTB{TB: t}
	far := &hangFakeTB{TB: t, deadline: time.Now().Add(1000 * time.Hour)}
	past := &hangFakeTB{TB: t, deadline: time.Unix(1, 0)}
	for _, c := range []struct {
		name  string
		value string
		tb    testing.TB
		want  time.Duration
	}{
		{"default without Deadline", "", hidden, 3 * time.Minute},
		{"default without a deadline", "", none, 3 * time.Minute},
		{"default with a far deadline", "", far, 3 * time.Minute},
		{"default with a near deadline", "", past, time.Millisecond},
		{"override", "5m", far, 5 * time.Minute},
		{"override with a near deadline", "5m", past, time.Millisecond},
		{"zero without a deadline", "0", none, HangLimitWithoutDeadline},
		{"zero with a near deadline", "0", past, time.Millisecond},
	} {
		t.Setenv(hangTestLimitEnv, c.value)
		if got := HangLimit(c.tb); got != c.want {
			t.Errorf("%s: limit = %s, want %s", c.name, got, c.want)
		}
	}
	// The time left shrinks while the test runs, so only its range is known.
	t.Setenv(hangTestLimitEnv, "0")
	if got := HangLimit(far); got <= HangLimitWithoutDeadline || got > 1000*time.Hour {
		t.Errorf("zero with a far deadline: limit = %s, want the time left", got)
	}
}

func TestHangLimitFailsTheTestOnAnInvalidValue(t *testing.T) {
	for _, value := range []string{"soon", "-1m"} {
		t.Setenv(hangTestLimitEnv, value)
		fake := &hangFakeTB{TB: t}
		got := HangLimit(fake)
		if got != 3*time.Minute {
			t.Errorf("limit with %q = %s, want the default", value, got)
		}
		if len(fake.errs) != 1 || !strings.Contains(fake.errs[0], "MILL_TEST_HANG_LIMIT") || !strings.Contains(fake.errs[0], value) {
			t.Errorf("errors with %q = %q, want one naming the variable and the value", value, fake.errs)
		}
		if fake.msg != "" {
			t.Errorf("Fatalf called with %q", fake.msg)
		}
	}
}

func TestHangContextReportsAnInvalidValueOnce(t *testing.T) {
	t.Setenv(hangTestLimitEnv, "soon")
	fake := &hangFakeTB{TB: t}
	HangContext(fake)
	if len(fake.errs) != 1 {
		t.Fatalf("errors = %q, want one", fake.errs)
	}
}

func TestHangContextNotesThePerTestLimitWhenItPasses(t *testing.T) {
	t.Setenv(hangTestLimitEnv, "1ms")
	tb := &hangFakeTB{TB: t, logs: make(chan string, 1)}
	ctx := HangContext(tb)
	<-ctx.Done()
	// Receive would wait only the 1ms set above.
	t.Setenv(hangTestLimitEnv, "")
	got := Receive(t, "the note of the passed per-test limit", tb.logs)
	if want := HangTestLimitNote + ": waited 1ms"; got != want {
		t.Fatalf("logged %q, want %q", got, want)
	}
	if !strings.Contains(got, "MILL_TEST_HANG_LIMIT") {
		t.Fatalf("logged %q, want it to name MILL_TEST_HANG_LIMIT", got)
	}
}

func TestHangContextIsCancelledWhenTheTestEnds(t *testing.T) {
	hangDefaultLimit(t)
	var ctx context.Context
	t.Run("inner", func(t *testing.T) {
		ctx = HangContext(t)
		if err := ctx.Err(); err != nil {
			t.Fatalf("context ended during the test: %v", err)
		}
	})
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Fatalf("context error after the test = %v, want %v", err, context.Canceled)
	}
}

func TestHangContextEndsAtTheLimit(t *testing.T) {
	ctx := HangContext(hangPast(t))
	<-ctx.Done()
	if err := ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("context error = %v, want %v", err, context.DeadlineExceeded)
	}
}

func TestHangContextNotesTheBinaryDeadlineWhenTheLimitPasses(t *testing.T) {
	tb := hangPast(t)
	tb.logs = make(chan string, 1)
	ctx := HangContext(tb)
	<-ctx.Done()
	got := Receive(t, "the note of the passed hang limit", tb.logs)
	if !strings.HasPrefix(got, HangDeadlineNote) {
		t.Fatalf("logged %q, want it to start with %q", got, HangDeadlineNote)
	}
	if strings.Contains(got, HangTestLimitNote) {
		t.Fatalf("logged %q, want no note of the per-test limit", got)
	}
}

func TestHangContextNotesNothingWhenTheTestEndsFirst(t *testing.T) {
	hangDefaultLimit(t)
	logs := make(chan string, 1)
	t.Run("inner", func(t *testing.T) {
		HangContext(&hangFakeTB{TB: t, deadline: time.Now().Add(time.Hour), logs: logs})
	})
	select {
	case got := <-logs:
		t.Fatalf("logged %q for a test that ended before the limit", got)
	default:
	}
}

func TestEventuallyReturnsAsSoonAsTheConditionHolds(t *testing.T) {
	hangDefaultLimit(t)
	calls := 0
	Eventually(t, "the first check", func() bool { calls++; return true })
	if calls != 1 {
		t.Fatalf("condition checked %d times, want 1", calls)
	}
	calls = 0
	Eventually(t, "the third check", func() bool { calls++; return calls == 3 })
	if calls != 3 {
		t.Fatalf("condition checked %d times, want 3", calls)
	}
}

func TestEventuallyChecksOnceMoreAfterTheLimit(t *testing.T) {
	fake := hangPast(t)
	calls := 0
	// The poll interval is never reached, so only the last check can be the second one.
	hangRun(func() {
		hangEventually(fake, "the last check", func() bool { calls++; return calls == 2 }, time.Millisecond, time.Hour)
	})
	if fake.msg != "" || calls != 2 {
		t.Fatalf("failure %q after %d checks, want success on the second", fake.msg, calls)
	}
}

func TestEventuallyFailsNamingWhatWasWaitedFor(t *testing.T) {
	fake := hangPast(t)
	returned := false
	hangRun(func() {
		Eventually(fake, "the marker file", func() bool { return false })
		returned = true
	})
	if returned || !strings.Contains(fake.msg, "the marker file") {
		t.Fatalf("returned = %v, failure %q, want a failure naming the marker file", returned, fake.msg)
	}
}

func TestReceiveReturnsTheValueOrZeroWhenClosed(t *testing.T) {
	hangDefaultLimit(t)
	ch := make(chan int, 1)
	ch <- 7
	if got := Receive(t, "a number", ch); got != 7 {
		t.Fatalf("received %d, want 7", got)
	}
	close(ch)
	if got := Receive(t, "the close", ch); got != 0 {
		t.Fatalf("received %d from a closed channel, want 0", got)
	}
}

func TestReceiveFailsNamingWhatWasWaitedFor(t *testing.T) {
	fake := hangPast(t)
	returned := false
	hangRun(func() {
		Receive(fake, "the worker's result", make(chan int))
		returned = true
	})
	if returned || !strings.Contains(fake.msg, "the worker's result") {
		t.Fatalf("returned = %v, failure %q, want a failure naming the worker's result", returned, fake.msg)
	}
}
