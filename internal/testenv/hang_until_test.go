package testenv

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// untilFake returns a TB without a deadline, so its waits end by their End long before their
// limit.
func untilFake(t *testing.T) *hangFakeTB {
	hangDefaultLimit(t)
	return &hangFakeTB{TB: t}
}

// endedEnd returns an End that has already ended.
func endedEnd(what string) End {
	c := make(chan struct{})
	close(c)
	return End{What: what, C: c}
}

// wantEndedFailure checks that a wait failed naming both what ended and what it waited for.
func wantEndedFailure(t *testing.T, returned bool, msg, ended, what string) {
	t.Helper()
	if returned {
		t.Fatalf("the wait returned after %q, want a failure", ended)
	}
	if !strings.Contains(msg, ended) || !strings.Contains(msg, what) || !strings.Contains(msg, "can no longer happen") {
		t.Fatalf("failure %q, want it to name %q and %q", msg, ended, what)
	}
}

func TestReceiveUntilReturnsTheValueThatArrivesBeforeTheEnd(t *testing.T) {
	hangDefaultLimit(t)
	ch := make(chan int)
	end := make(chan struct{})
	defer close(end)
	go func() { ch <- 7 }()
	if got := ReceiveUntil(t, "a number", ch, End{What: "the producer returned", C: end}); got != 7 {
		t.Fatalf("received %d, want 7", got)
	}
}

func TestReceiveUntilFailsWhenTheProducerEndsFirst(t *testing.T) {
	fake := untilFake(t)
	end := make(chan struct{})
	returned := false
	hangRun(func() {
		go close(end)
		ReceiveUntil(fake, "the worker's result", make(chan int), End{What: "mill run returned", C: end})
		returned = true
	})
	wantEndedFailure(t, returned, fake.msg, "mill run returned", "the worker's result")
}

func TestReceiveUntilSucceedsWhenTheValueWasDeliveredBeforeTheEnd(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 7
	fake := untilFake(t)
	got := 0
	hangRun(func() { got = ReceiveUntil(fake, "a number", ch, endedEnd("the producer returned")) })
	if fake.msg != "" || got != 7 {
		t.Fatalf("received %d with failure %q, want 7 and no failure", got, fake.msg)
	}
}

func TestReceiveUntilKeepsTheHangLimitMessage(t *testing.T) {
	fake := hangPast(t)
	hangRun(func() {
		hangReceiveUntil(fake, "the worker's result", make(chan int), End{What: "never"}, time.Millisecond)
	})
	if want := "waited 1ms to receive the worker's result, and nothing arrived"; fake.msg != want {
		t.Fatalf("failure %q, want %q", fake.msg, want)
	}
}

func TestSendUntilReturnsWhenTheSendIsTaken(t *testing.T) {
	hangDefaultLimit(t)
	ch := make(chan int)
	got := make(chan int, 1)
	end := make(chan struct{})
	defer close(end)
	go func() { got <- <-ch }()
	SendUntil(t, "a number", ch, 7, End{What: "the consumer returned", C: end})
	if v := Receive(t, "what the consumer received", got); v != 7 {
		t.Fatalf("consumer received %d, want 7", v)
	}
}

func TestSendUntilFailsWhenTheConsumerEndsFirst(t *testing.T) {
	fake := untilFake(t)
	end := make(chan struct{})
	returned := false
	hangRun(func() {
		go close(end)
		SendUntil(fake, "the next request", make(chan int), 7, End{What: "the server stopped", C: end})
		returned = true
	})
	wantEndedFailure(t, returned, fake.msg, "the server stopped", "the next request")
}

func TestSendUntilSucceedsWhenTheSendCouldBeTakenAtTheEnd(t *testing.T) {
	ch := make(chan int, 1)
	fake := untilFake(t)
	hangRun(func() { SendUntil(fake, "a number", ch, 7, endedEnd("the consumer returned")) })
	if fake.msg != "" {
		t.Fatalf("failure %q, want none for a send that could be taken", fake.msg)
	}
	if v := <-ch; v != 7 {
		t.Fatalf("sent %d, want 7", v)
	}
}

func TestSendUntilKeepsAHangLimitMessage(t *testing.T) {
	fake := hangPast(t)
	hangRun(func() {
		hangSendUntil(fake, "the next request", make(chan int), 7, End{What: "never"}, time.Millisecond)
	})
	if want := "waited 1ms to send the next request, and it was not taken"; fake.msg != want {
		t.Fatalf("failure %q, want %q", fake.msg, want)
	}
}

func TestEventuallyUntilReturnsWhenTheConditionBecomesTrue(t *testing.T) {
	hangDefaultLimit(t)
	var ready atomic.Bool
	checked := make(chan struct{})
	end := make(chan struct{})
	defer close(end)
	go func() {
		<-checked
		ready.Store(true)
	}()
	first := true
	hangEventuallyUntil(t, "the marker", func() bool {
		if first {
			first = false
			close(checked)
		}
		return ready.Load()
	}, End{What: "the producer returned", C: end}, HangLimit(t), time.Millisecond)
	if !ready.Load() {
		t.Fatal("EventuallyUntil returned before the condition held")
	}
}

func TestEventuallyUntilFailsWhenTheProducerEndsFirst(t *testing.T) {
	fake := untilFake(t)
	end := make(chan struct{})
	returned := false
	hangRun(func() {
		go close(end)
		EventuallyUntil(fake, "the marker file", func() bool { return false }, End{What: "mill run returned", C: end})
		returned = true
	})
	wantEndedFailure(t, returned, fake.msg, "mill run returned", "the marker file")
}

func TestEventuallyUntilSucceedsWhenTheConditionHeldAtTheEnd(t *testing.T) {
	fake := untilFake(t)
	calls := 0
	// The poll interval is never reached, so the second check can only be the one made
	// after the end was seen.
	hangRun(func() {
		hangEventuallyUntil(fake, "the marker", func() bool { calls++; return calls == 2 },
			endedEnd("the producer returned"), HangLimitWithoutDeadline, time.Hour)
	})
	if fake.msg != "" || calls != 2 {
		t.Fatalf("failure %q after %d checks, want success on the second", fake.msg, calls)
	}
}
