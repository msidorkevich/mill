package tui

import (
	"strings"
	"testing"
)

func TestRetryTakenUpByRunningSchedulerShowsNotice(t *testing.T) {
	t.Parallel()
	line := "retry requested: the running scheduler (pid 4242) puts the blocked and failed tasks of g1 back to pending and runs them; follow it with mill watch"
	// A sent-back task retries by running its goal, which a running scheduler takes up.
	actPanes(t, "g1/s", func(t *testing.T, r *actRig) {
		m, f := r.m, r.f
		f.Script(FakeResult{Stdout: line + "\n"}, "run", "g1", "--retry-blocked")
		drain(m, press(m, "r"))
		if m.notice != line || m.status != "" {
			t.Fatalf("notice = %q, status = %q; want the request line as a notice", m.notice, m.status)
		}
		if v := screen(m); strings.Contains(v, "✗ retry requested") {
			t.Errorf("the request line is shown as an error:\n%s", v)
		}
	})
}

func TestRetryRefusedIsNoNotice(t *testing.T) {
	t.Parallel()
	actPanes(t, "g1/s", func(t *testing.T, r *actRig) {
		m, f := r.m, r.f
		f.Script(FakeResult{Stderr: "mill run: a scheduler is already running for this repository (pid 4242) for goal g9 only\n", Code: 1},
			"run", "g1", "--retry-blocked")
		drain(m, press(m, "r"))
		if m.notice != "" {
			t.Errorf("notice = %q, want none for a refused retry", m.notice)
		}
	})
}
