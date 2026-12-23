package needs

import (
	"context"
	"errors"
	"slices"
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

func mergedTasks(ids ...string) func(context.Context, string) (bool, error) {
	return func(_ context.Context, id string) (bool, error) { return slices.Contains(ids, id), nil }
}

func TestNeedsNamesOwnAndParentPRs(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c", "a"}, []string{"d", "a", "b"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "main", prURL("600"))
	f.publish("g1/c", "review/g1/a", prURL("602"))
	f.publish("g1/d", "review/g1/a", prURL("603"))
	for name, tc := range map[string]struct {
		merged []string
		c, d   string
	}{
		"open parents": {c: "g1/c #602 — waits for #599 (g1/a)", d: "g1/d #603 — waits for #599, #600"},
		"merged parent": {merged: []string{"g1/a"},
			c: "g1/c #602 — waits for #599 (merged; mill lands it)",
			d: "g1/d #603 — waits for #599 (merged; mill lands it), #600"},
	} {
		got := lines(t, f, Options{Merged: mergedTasks(tc.merged...)})
		if got["g1/c"] != tc.c || got["g1/d"] != tc.d || got["g1/a"] != "g1/a #599 — review and merge" {
			t.Errorf("%s: lines = %q, want c %q and d %q", name, got, tc.c, tc.d)
		}
	}
}

func TestNeedsNamesThePROfALandedParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "review/g1/a", prURL("602"))
	f.status("g1/a", store.TaskLanded)
	if got := lines(t, f, Options{}); got["g1/b"] != "g1/b #602 — waits for #599 (g1/a)" {
		t.Errorf("lines = %q, want g1/b to wait for #599", got)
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

func TestNeedsFailsWhenTheMergeCheckCannotDecide(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "review/g1/a", prURL("602"))
	boom := errors.New("boom")
	_, err := Compute(f.ctx, f.s, Options{Base: "main", Merged: func(context.Context, string) (bool, error) { return false, boom }})
	if !errors.Is(err, boom) {
		t.Errorf("Compute error = %v, want the merge check's", err)
	}
}
