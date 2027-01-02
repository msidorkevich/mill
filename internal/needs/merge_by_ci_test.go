package needs

import (
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// nmcCompute computes the items with a CI status hook configured or not.
func nmcCompute(f *fixture, hook bool) []Item {
	f.t.Helper()
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true, CIHook: hook})
	if err != nil {
		f.t.Fatalf("Compute: %v", err)
	}
	return got
}

// nmcMerges maps the task of each merge item to the item.
func nmcMerges(items []Item) map[string]Item {
	out := map[string]Item{}
	for _, it := range items {
		if it.Kind == KindMerge {
			out[it.TaskID] = it
		}
	}
	return out
}

// nmcRecord records a CI result of the published head of id and applies it to the task.
func nmcRecord(f *fixture, id, state string) {
	f.t.Helper()
	f.ci(id, state)
	if state != "pending" {
		if _, err := f.s.SetCIStatus(f.ctx, id, "abc", state); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestMergeByCIListsReportedTasksWithTheirState(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"}, []string{"d"})
	for _, id := range []string{"g1/a", "g1/b", "g1/c", "g1/d"} {
		f.publish(id, "main", "")
	}
	nmcRecord(f, "g1/a", "success")
	nmcRecord(f, "g1/b", "failure")
	nmcRecord(f, "g1/c", "pending")

	got := nmcMerges(nmcCompute(f, true))
	want := map[string][2]string{
		"g1/a": {"success", "ci-green"},
		"g1/b": {"failure", "ci-red"},
		"g1/c": {"pending", "CI running"},
	}
	if len(got) != len(want) {
		t.Errorf("merge items = %+v, want a, b and c only", got)
	}
	for id, w := range want {
		if it := got[id]; it.CI != w[0] || it.CILabel != w[1] {
			t.Errorf("%s: CI = %q, label = %q; want %q, %q", id, it.CI, it.CILabel, w[0], w[1])
		}
	}

	got = nmcMerges(nmcCompute(f, false))
	if d := got["g1/d"]; len(got) != 4 || d.CI != CINone || d.CILabel != "" {
		t.Errorf("without a hook merge items = %+v, want all four, d without a CI state", got)
	}
}

func TestMergeByCIListsMergeableTaskLikeCIGreen(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ forge, what string }{
		{"mergeable", "review and merge"},
		{"conflicting", "waiting: forge reports conflicting"},
		{"", "waiting: forge has not reported mergeable"},
	} {
		item := func(status string) Item {
			f := newFixture(t)
			f.goal([]string{"a"})
			f.publish("g1/a", "main", "https://github.com/o/r/pull/12")
			if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, "g1", "g1/a", map[string]any{"sha": "abc",
				"state": "success", "draft": false, "mergeable": tc.forge}); err != nil {
				t.Fatal(err)
			}
			f.status("g1/a", status)
			return nmcMerges(nmcCompute(f, true))["g1/a"]
		}
		green, got := item(store.TaskCIGreen), item(store.TaskMergeable)
		if !reflect.DeepEqual(got, green) {
			t.Errorf("forge %q: mergeable item = %+v, want the ci-green one %+v", tc.forge, got, green)
		}
		safe := tc.forge == "mergeable"
		if got.What != tc.what || got.CILabel != "ci-green" || got.Mergeable != safe {
			t.Errorf("forge %q: item = %+v, want %q, ci-green, Mergeable %v", tc.forge, got, tc.what, safe)
		}
		if command := "merge #12 on the forge"; safe && got.Command != command {
			t.Errorf("Command = %q, want %q", got.Command, command)
		}
	}
}

func TestMergeByCIRepublishedHeadIsRunning(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"success", "failure"} {
		f := newFixture(t)
		f.goal([]string{"a"})
		f.publish("g1/a", "main", "")
		nmcRecord(f, "g1/a", state)
		if err := f.s.SetBranchPublished(f.ctx, "g1/a", "review/g1/a", "def"); err != nil {
			t.Fatal(err)
		}
		it := nmcMerges(nmcCompute(f, true))["g1/a"]
		if it.CI != "pending" || it.CILabel != "CI running" {
			t.Errorf("after %s at the old head: item = %+v, want pending, CI running", state, it)
		}
	}
}

func TestMergeByCIKeepsOtherItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"}, []string{"c"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/1")
	f.publish("g1/b", "review/g1/a", "https://github.com/o/r/pull/2")
	f.publish("g1/c", "main", "")
	f.hookRun("g1/c", "publish", 1, false, "boom\n")
	nmcRecord(f, "g1/b", "pending")
	if _, err := f.s.SyncPRComments(f.ctx, "g1/a", []store.PRCommentInput{{ID: "1", Author: "r", Body: "rename"}}); err != nil {
		t.Fatal(err)
	}
	opts := Options{Base: "main", AutoPublish: true, CIHook: true, Now: nmcNow,
		Watch: func(string) (store.KeeperWatch, bool) { return store.KeeperWatch{}, false }}
	kinds := func() map[string]string {
		items, err := Compute(f.ctx, f.s, opts)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, it := range items {
			out[it.Kind+" "+it.TaskID] = it.What
		}
		return out
	}
	got := kinds()
	for _, want := range []string{KindHookFailed + " g1/c", KindPRComments + " g1/a", KindNoWatch + " ", KindMerge + " g1/b"} {
		if _, ok := got[want]; !ok {
			t.Errorf("items %v lack %q", got, want)
		}
	}
	if _, ok := got[KindMerge+" g1/a"]; ok {
		t.Errorf("g1/a has no CI record but is listed: %v", got)
	}
	if w := got[KindMerge+" g1/b"]; w != "waiting: parent g1/a (#1) to land" {
		t.Errorf("g1/b What = %q, want it to name the unlisted parent", w)
	}
	// With a watch the goal's stale merge check is listed although g1/a is hidden.
	opts.Watch = nil
	if got := kinds(); got[KindStaleMerges+" "] == "" {
		t.Errorf("items %v lack stale-merges", got)
	}
}

func TestMergeByCIStaleMergesWithOnlyHiddenItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	items, err := Compute(f.ctx, f.s, Options{Base: "main", CIHook: true, Now: nmcNow})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Kind != KindStaleMerges {
		t.Errorf("items = %+v, want only stale-merges", items)
	}
}

func TestMergeByCIRedSentBackListedWithFailingChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	nmcRecord(f, "g1/a", "failure")
	const reason = "CI failed at abc: unit, lint"
	if err := f.s.RequestChanges(f.ctx, "g1/a", 1, []string{"fix unit"}, reason); err != nil {
		t.Fatal(err)
	}
	items := nmcCompute(f, true)
	if len(items) == 0 || items[0].Kind != KindDecide || items[0].TaskID != "g1/a" || items[0].Reason != reason {
		t.Errorf("items = %+v, want the sent-back item of g1/a with reason %q", items, reason)
	}
}

func nmcNow() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) }
