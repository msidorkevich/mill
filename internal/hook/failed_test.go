package hook

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func runEv(t *testing.T, seq int64, event string, exit int, timedOut bool, tail string) store.Event {
	t.Helper()
	b, err := json.Marshal(map[string]any{"event": event, "exit_code": exit, "timed_out": timedOut, "output_tail": tail})
	if err != nil {
		t.Fatal(err)
	}
	return store.Event{Seq: seq, Kind: RunEvent, Data: b}
}

func TestPublishFailureReportsLatestPublishRun(t *testing.T) {
	long := strings.Repeat("x", 200)
	cases := []struct {
		name       string
		evs        []store.Event
		wantReason string
		wantFailed bool
	}{
		{"no publish run", nil, "", false},
		{"succeeded", []store.Event{runEv(t, 1, EventPublish, 0, false, "https://h/pull/1")}, "", false},
		{"exit non-zero", []store.Event{runEv(t, 1, EventPublish, 1, false, "pushing\nerror: gh: not logged in\n\n")},
			"exit 1: error: gh: not logged in", true},
		{"exit without output", []store.Event{runEv(t, 1, EventPublish, 3, false, "")}, "exit 3", true},
		{"timed out", []store.Event{runEv(t, 1, EventPublish, -1, true, "waiting")}, "timed out", true},
		{"failed after success", []store.Event{
			runEv(t, 1, EventPublish, 0, false, "https://h/pull/1"),
			runEv(t, 2, EventPublish, 2, false, "boom")}, "exit 2: boom", true},
		{"re-run succeeded", []store.Event{
			runEv(t, 1, EventPublish, 2, false, "boom"),
			runEv(t, 2, EventPublish, 0, false, "opened https://h/pull/2")}, "", false},
		{"later update recorded a PR URL", []store.Event{
			runEv(t, 1, EventPublish, 2, false, "boom"),
			runEv(t, 2, EventUpdate, 0, false, "https://h/pull/2")}, "", false},
		{"later status run does not count", []store.Event{
			runEv(t, 1, EventPublish, 2, false, "boom"),
			runEv(t, 2, EventStatus, 0, false, "https://h/pull/2")}, "exit 2: boom", true},
		{"long line is cut", []store.Event{runEv(t, 1, EventPublish, 1, false, long)},
			"exit 1: " + strings.Repeat("x", maxFailureLine-1) + "…", true},
	}
	for _, c := range cases {
		reason, failed, err := PublishFailure(c.evs)
		if err != nil {
			t.Fatalf("%s: PublishFailure: %v", c.name, err)
		}
		if reason != c.wantReason || failed != c.wantFailed {
			t.Errorf("%s: PublishFailure = (%q, %v), want (%q, %v)", c.name, reason, failed, c.wantReason, c.wantFailed)
		}
	}
}

func TestPublishFailureRejectsCorruptEvent(t *testing.T) {
	_, _, err := PublishFailure([]store.Event{{Seq: 4, Kind: RunEvent, Data: []byte("{")}})
	if err == nil {
		t.Fatal("PublishFailure accepted a corrupt hook-run event")
	}
}
