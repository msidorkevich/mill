//go:build e2e

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ciE2EShows asserts the CI block of `mill task show` for g1/a.
func ciE2EShows(t *testing.T, root, state, sha string) {
	t.Helper()
	r := run(t, root, nil, "task", "show", ciE2ETask)
	want := "\nCI:\n  state  " + state + "\n  sha    " + sha[:8] + "\n"
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Errorf("task show lacks %q: %+v", want, r)
	}
}

func TestCIEndToEndKeepWatchSendsAFailureBackAndShowsTheFix(t *testing.T) {
	t.Parallel()
	root, bare, h := ciE2ESetup(t)
	s := openTestStore(t, root)
	old := ciPollPublishedSHA(t, s, ciE2ETask)
	ciE2EStatus(t, h, "pending")
	h.ciPollCalls(t)

	out := &bytes.Buffer{}
	var fixed string // the head published after the fix
	var queries []int
	passes := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		passes++
		queries = append(queries, len(h.ciPollCalls(t)))
		switch passes {
		case 1: // pending was reported; a non-final state stays due
			if got := ciE2EColumn(t, root); got != "pending" {
				t.Errorf("review CI after pass 1 = %q, want pending", got)
			}
			ciE2EStatus(t, h, "failure",
				hook.StatusCheck{Name: "unit", State: "failure", URL: "https://example.test/checks/unit", Summary: "FAIL TestA"})
		case 2: // the failure sent the task back; the next run fixes it and its approval publishes it
			rsbWantSentBack(t, s, ciE2ETask, old, "unit")
			if got := ciPollPublishedSHA(t, s, ciE2ETask); got != old {
				t.Errorf("published head = %s after the send-back, want unchanged %s", got, old)
			}
			if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
				t.Fatalf("run g1 after the send-back: %+v", r)
			}
			if r := run(t, root, nil, "review", "approve", ciE2ETask); r.code != ExitOK {
				t.Fatalf("approve the fix: %+v", r)
			}
			fixed = ciPollPublishedSHA(t, s, ciE2ETask)
			if fixed == old {
				t.Fatalf("%s was not re-published after the failure:\n%s", ciE2ETask, out)
			}
			stale := "stale (" + old[:8] + ")"
			ciE2EShows(t, root, stale, old)
			if got := ciE2EColumn(t, root); got != stale {
				t.Errorf("review CI after the re-publish = %q, want %q", got, stale)
			}
			ciE2EStatus(t, h, "success")
		case 3: // success at the new head
			ciE2EShows(t, root, "success", fixed)
			if got := ciE2EColumn(t, root); got != "success" {
				t.Errorf("review CI after pass 3 = %q, want success", got)
			}
		case 4: // success is final at the published head: nothing was due
			return false
		}
		select {
		case <-time.After(time.Millisecond):
			return true
		case <-ctx.Done():
			return false
		}
	}

	// The deadline, the test binary's, only ends a watch that stopped calling wait.
	ctx, cancel := context.WithTimeout(context.Background(), testenv.HangLimit(t))
	defer cancel()
	var errb bytes.Buffer
	env := Env{Stdout: out, Stderr: &errb, Dir: root, KeepWait: wait}
	code := Run(ctx, env, []string{"keep", "g1", "--watch", "--interval", keepMinInterval.String()})
	if code != ExitOK || passes != 4 {
		t.Fatalf("code = %d after %d passes\nstdout:\n%s\nstderr:\n%s", code, passes, out, errb.String())
	}
	// Pass 2 reads the failure, then reads CI again before the fix starts.
	if want := []int{1, 2, 1, 0}; !reflect.DeepEqual(queries, want) {
		t.Errorf("status hook runs per pass = %v, want %v", queries, want)
	}

	// The CI lines and the per-pass summaries, in the order printed.
	var lines []string
	for _, l := range strings.Split(out.String(), "\n") {
		summary := strings.HasPrefix(l, "  "+ciE2ETask+"  pending at ") ||
			strings.HasPrefix(l, "  "+ciE2ETask+"  failure at ") || strings.HasPrefix(l, "  "+ciE2ETask+"  success at ")
		if summary || strings.Contains(l, ": CI ") {
			lines = append(lines, l)
		}
	}
	want := []string{
		"g1/a: CI pending at " + old[:8] + " " + ciE2EURL,
		"  g1/a  pending at " + old[:8],
		"g1/a: CI failure at " + old[:8] + ": unit " + ciE2EURL,
		"g1/a: CI triage cannot decide whether the failure at " + old[:8] + " is caused by this change: check unit has no log; handing it to the CI fixer",
		"g1/a: CI failed at " + old[:8] + " (unit); sent back to the implementer",
		"  g1/a  failure at " + old[:8],
		"g1/a: CI success at " + fixed[:8] + " " + ciE2EURL,
		"  g1/a  success at " + fixed[:8],
	}
	if !reflect.DeepEqual(lines, want) {
		t.Errorf("CI lines =\n%s\nwant\n%s\noutput:\n%s", strings.Join(lines, "\n"), strings.Join(want, "\n"), out)
	}

	evs, err := s.TaskEvents(context.Background(), ciE2ETask)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []string
	for _, ev := range evs {
		if ev.Kind != cistatus.Event {
			continue
		}
		var d struct{ SHA, State string }
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, d.State+" "+d.SHA)
	}
	if want := []string{"pending " + old, "failure " + old, "success " + fixed}; !reflect.DeepEqual(recorded, want) {
		t.Errorf("%s events = %v, want %v", cistatus.Event, recorded, want)
	}

	if n := rsbStarted(t, s, ciE2ETask); n != 1 {
		t.Errorf("%s has %d %s events after the fix, want 1", ciE2ETask, n, keeper.CIFixStartedEvent)
	}

	// The fix went through the fake implementer and verifier and reached the remote.
	if got := remoteRefs(t, bare)["refs/heads/review/g1/a"]; got != fixed {
		t.Errorf("review branch = %s, want %s", got, fixed)
	}
	if got := gitC(t, bare, "show", fixed+":a.txt"); strings.TrimSpace(got) != "fixed" {
		t.Errorf("a.txt on the review branch = %q, want fixed", got)
	}
	if tk, err := s.GetTask(context.Background(), ciE2ETask); err != nil || tk.Status != store.TaskCIGreen {
		t.Errorf("%s = %+v, %v; want ci-green", ciE2ETask, tk, err)
	}
}
