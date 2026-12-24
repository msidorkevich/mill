package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// lines is "<subject> — <what>" of every item, by task id.
func lines(t *testing.T, f *fixture, opts Options) map[string]string {
	t.Helper()
	opts.Base, opts.AutoPublish = "main", true
	got, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	out := map[string]string{}
	for _, it := range got {
		out[it.TaskID] = it.Subject() + " — " + it.What
	}
	return out
}

func prURL(n string) string { return "https://github.com/o/r/pull/" + n }

func TestNeedsNamesOwnAndParentPRs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c", "a"}, []string{"d", "b", "a"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "main", prURL("600"))
	f.publish("g1/c", "review/g1/a", prURL("602"))
	f.publish("g1/d", "review/g1/a", prURL("603"))
	f.safe("g1/a")
	got := lines(t, f, Options{})
	want := map[string]string{
		"g1/a": "g1/a #599 — review and merge",
		"g1/b": "g1/b #600 — waiting: CI running at abc",
		"g1/c": "g1/c #602 — waiting: parent g1/a (#599) to land",
		"g1/d": "g1/d #603 — waiting: parent g1/a (#599) to land",
	}
	for id, w := range want {
		if got[id] != w {
			t.Errorf("%s line = %q, want %q", id, got[id], w)
		}
	}
}

func TestNeedsStackedPROfALandedParentWaitsForItsRetarget(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "review/g1/a", prURL("602"))
	f.safe("g1/b")
	f.status("g1/a", store.TaskLanded)
	if got := lines(t, f, Options{}); got["g1/b"] != "g1/b #602 — waiting: PR targets review/g1/a, not main" {
		t.Errorf("lines = %q, want g1/b to wait for its retarget onto main", got)
	}
}

func TestNeedsSaysNoPRYetForATaskWithoutOne(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	f.stop("g1/a", store.TaskBlocked, "conflict")
	f.publish("g1/b", "main", "")
	f.hookRun("g1/b", "publish", 1, false, "boom")
	got := lines(t, f, Options{})
	if got["g1/a"] != "g1/a no PR yet — fix the cause and retry, or drop; waits for the operator" || got["g1/b"] != "g1/b — PR not opened: exit 1: boom" {
		t.Errorf("lines = %q", got)
	}
}
