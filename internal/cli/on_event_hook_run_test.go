package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// onEventHookRunRepo is onEventPlan approved as g1 with the recording on_event hook writing
// to the returned file, g1/a blocked with reason "test" and every pending event delivered, the
// file then emptied.
func onEventHookRunRepo(t *testing.T) (root, file string) {
	t.Helper()
	file = filepath.Join(t.TempDir(), "events.jsonl")
	root = onEventRepo(t, onEventScript, recordingOnEvent(t, file))
	for _, args := range [][]string{{"plan", "--file", writePlan(t, onEventPlan)}, {"plan", "approve", "g1"}} {
		if r := run(t, root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	setStatus(t, root, "g1/a", store.TaskBlocked)
	if r := run(t, root, nil, "init"); r.code != ExitOK { // delivers the blocked event
		t.Fatalf("init: %+v", r)
	}
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return root, file
}

// onEventHookRuns returns the event of each hook-run event of id, oldest first.
func onEventHookRuns(t *testing.T, root, id string) []string {
	t.Helper()
	evs, err := openTestStore(t, root).TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range evs {
		if e.Kind != hook.RunEvent {
			continue
		}
		var d struct {
			Event string `json:"event"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d.Event)
	}
	return out
}

func TestHookRunEventBlockedRunsOnEventWithTaskStatusAndReason(t *testing.T) {
	t.Parallel()
	root, file := onEventHookRunRepo(t)
	before := onEventHookRuns(t, root, "g1/a")
	r := run(t, root, nil, "hook", "run", "g1/a", "--event", "blocked")
	if r.code != ExitOK || !strings.Contains(r.stdout, "hook on_event (blocked) for g1/a succeeded") {
		t.Fatalf("hook run: %+v", r)
	}
	lines := readLines(t, file)
	want := `{"event":"blocked","task_id":"g1/a","status":"blocked","reason":"test"}`
	if len(lines) != 1 || lines[0] != want {
		t.Fatalf("hook lines = %q, want [%s]", lines, want)
	}
	after := onEventHookRuns(t, root, "g1/a")
	if len(after) != len(before)+1 || after[len(after)-1] != "blocked" {
		t.Errorf("hook-run events of g1/a = %q (before %q), want one more for blocked", after, before)
	}
}

func TestHookRunOnEventAcceptsAnyTaskStatus(t *testing.T) {
	t.Parallel()
	root, file := onEventHookRunRepo(t)
	// g1/b never ran: it is pending, and on_event still runs for it.
	r := run(t, root, nil, "hook", "run", "g1/b", "--event", "landed")
	if r.code != ExitOK {
		t.Fatalf("hook run: %+v", r)
	}
	want := `{"event":"landed","task_id":"g1/b","status":"pending","reason":null}`
	if lines := readLines(t, file); len(lines) != 1 || lines[0] != want {
		t.Fatalf("hook lines = %q, want [%s]", lines, want)
	}
}

func TestHookRunOnEventUnsetFails(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	for _, event := range []string{"blocked", "failed", "verified", "landed"} {
		r := run(t, root, nil, "hook", "run", "g1/a", "--event", event)
		if r.code != ExitError || !strings.Contains(r.stderr, "hook on_event is not configured; set on_event in .mill/config.toml") {
			t.Errorf("%s: %+v, want a failure saying on_event is not configured", event, r)
		}
	}
	if runs := onEventHookRuns(t, root, "g1/a"); len(runs) != 0 {
		t.Errorf("hook-run events = %q, want none", runs)
	}
}

func TestHookRunUnknownEventNamesEveryAcceptedEvent(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	for _, event := range []string{"merge", "needs_you"} {
		r := run(t, root, nil, "hook", "run", "g1/a", "--event", event)
		if r.code != ExitUsage || !strings.Contains(r.stderr, `unknown --event "`+event+`"`) {
			t.Fatalf("%s: %+v", event, r)
		}
		for _, want := range []string{"publish", "update", "status", "blocked", "failed", "verified", "landed",
			"--event publish|update|status|blocked|failed|verified|landed"} {
			if !strings.Contains(r.stderr, want) {
				t.Errorf("%s: stderr lacks %q:\n%s", event, want, r.stderr)
			}
		}
	}
}
