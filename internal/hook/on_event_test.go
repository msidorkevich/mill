package hook

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestOnEventRunsForEachEventWithDocumentAndRecordsRun(t *testing.T) {
	t.Parallel()
	for _, event := range []string{EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou} {
		t.Run(event, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			cfg := hookConfig(t)
			cfg.OnPublish = "touch '" + f.path("publish") + "'"
			cfg.OnEvent = f.recordingHook(t, "")
			doc := Document{Schema: Schema, Event: event, GoalID: "g1", TaskID: "g1/a", Status: "blocked", Reason: "gate failed"}

			res, err := f.runner(cfg, 0).Run(context.Background(), event, "g1", "g1/a", doc)
			if err != nil {
				t.Fatal(err)
			}
			if res.Skipped || res.Failed() {
				t.Fatalf("result = %+v, want a successful run", res)
			}
			if got := strings.TrimSpace(read(t, f.path("event"))); got != event {
				t.Errorf("MILL_HOOK_EVENT = %q, want %q", got, event)
			}
			var got Document
			if err := json.Unmarshal([]byte(read(t, f.path("stdin"))), &got); err != nil {
				t.Fatalf("stdin is not JSON: %v", err)
			}
			if got.Event != event || got.TaskID != "g1/a" || got.Status != "blocked" || got.Reason != "gate failed" {
				t.Errorf("stdin document = %+v", got)
			}
			ev, d := onlyEvent(t, f.st)
			if ev.GoalID != "g1" || ev.TaskID != "g1/a" || d.Event != event || d.Command != cfg.OnEvent || d.ExitCode != 0 {
				t.Errorf("recorded event %q/%q, data %+v", ev.GoalID, ev.TaskID, d)
			}
		})
	}
}

func TestOnEventUnconfiguredIsSkipped(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnPublish = "true"
	res, err := f.runner(cfg, 0).Run(context.Background(), EventBlocked, "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Skipped {
		t.Fatalf("result = %+v, want Skipped", res)
	}
	if evs := hookEvents(t, f.st); len(evs) != 0 {
		t.Errorf("recorded %d %s events for a skipped hook", len(evs), RunEvent)
	}
}

func TestOnEventFailureForTaskSuggestsRerunWithEvent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnEvent = "echo 'webhook refused' >&2; exit 4"
	res, err := f.runner(cfg, 0).Run(context.Background(), EventFailed, "g1", "g1/a", struct{}{})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 4 {
		t.Fatalf("exit = %d, want 4", res.ExitCode)
	}
	want := "hook on_event (failed) for g1/a failed (exit 4): webhook refused; re-run it with `mill hook run g1/a --event failed`\n"
	if f.stderr.String() != want {
		t.Errorf("stderr = %q, want %q", f.stderr.String(), want)
	}
}

func TestOnEventFailureForGoalItemSaysItIsReportedAgain(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	cfg := hookConfig(t)
	cfg.OnEvent = "echo 'webhook refused' >&2; exit 4"
	if _, err := f.runner(cfg, 0).Run(context.Background(), EventNeedsYou, "g1", "", struct{}{}); err != nil {
		t.Fatal(err)
	}
	want := "hook on_event (needs_you) for goal g1 failed (exit 4): webhook refused; the item is reported again when it reappears\n"
	if f.stderr.String() != want {
		t.Errorf("stderr = %q, want %q", f.stderr.String(), want)
	}
	ev, d := onlyEvent(t, f.st)
	if ev.GoalID != "g1" || ev.TaskID != "" || d.Event != EventNeedsYou || d.ExitCode != 4 {
		t.Errorf("recorded event %q/%q, data %+v", ev.GoalID, ev.TaskID, d)
	}
}

func TestIsOnEventNamesOnlyTheOnEventEvents(t *testing.T) {
	t.Parallel()
	for _, e := range []string{EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou} {
		if !IsOnEvent(e) {
			t.Errorf("IsOnEvent(%q) = false", e)
		}
	}
	for _, e := range []string{EventPublish, EventUpdate, EventStatus, EventPRState, "", "pending"} {
		if IsOnEvent(e) {
			t.Errorf("IsOnEvent(%q) = true", e)
		}
	}
}
