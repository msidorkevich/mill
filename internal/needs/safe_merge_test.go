package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// smRecord records a ci-status event of id with the given fields over a green, ready and
// mergeable record at the published head "abc"; a nil value leaves the field out.
func smRecord(f *fixture, id string, fields map[string]any) {
	f.t.Helper()
	d := map[string]any{"sha": "abc", "state": "success", "draft": false, "mergeable": "mergeable"}
	for k, v := range fields {
		if v == nil {
			delete(d, k)
			continue
		}
		d[k] = v
	}
	g, _ := store.SplitTaskID(id)
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, g, id, d); err != nil {
		f.t.Fatal(err)
	}
	if st, _ := d["state"].(string); st == "success" || st == "failure" {
		if _, err := f.s.SetCIStatus(f.ctx, id, d["sha"].(string), st); err != nil {
			f.t.Fatal(err)
		}
	}
}

// smMerge is the merge item of id.
func smMerge(t *testing.T, f *fixture, opts Options, id string) Item {
	t.Helper()
	opts.Base, opts.Forge = "main", "GitHub"
	items, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	for _, it := range items {
		if it.Kind == KindMerge && it.TaskID == id {
			return it
		}
	}
	t.Fatalf("Compute = %+v, want a merge item of %s", items, id)
	return Item{}
}

func TestMergeItemOfSafePRIsReviewAndMergeWithCommand(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.status("g1/a", store.TaskLanded)
	f.publish("g1/b", "main", prURL("12"))
	smRecord(f, "g1/b", nil)
	it := smMerge(t, f, Options{}, "g1/b")
	if it.What != "review and merge" || it.Command != "merge #12 on GitHub" || it.Key != "m" || !it.Mergeable || it.Info {
		t.Errorf("item = %+v, want a mergeable \"review and merge\" with merge #12 on GitHub", it)
	}
}

func TestMergeItemWaitsUntilSafe(t *testing.T) {
	t.Parallel()
	ciFix := func(state string) []store.KeeperWork {
		return []store.KeeperWork{{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: state}}
	}
	for _, tc := range []struct {
		name   string
		fields map[string]any
		work   []store.KeeperWork
		want   string
	}{
		{"older head", map[string]any{"sha": "old"}, nil, "waiting: CI running at abc"},
		{"pending", map[string]any{"state": "pending"}, nil, "waiting: CI running at abc"},
		{"red", map[string]any{"state": "failure"}, nil, "waiting: CI red at abc: checks; the keeper's CI fixer takes it"},
		{"ci fix queued", map[string]any{"state": "failure"}, ciFix(store.KeeperWorkQueued), "waiting: CI red at abc: checks; CI fix running for checks"},
		{"ci fix running", map[string]any{"state": "failure"}, ciFix(store.KeeperWorkRunning), "waiting: CI red at abc: checks; CI fix running for checks"},
		{"draft", map[string]any{"draft": true}, nil, "waiting: still a draft"},
		{"draft unknown", map[string]any{"draft": nil}, nil, "waiting: draft state unknown"},
		{"conflicting", map[string]any{"mergeable": "conflicting"}, nil, "waiting: forge reports conflicting"},
		{"mergeability unknown", map[string]any{"mergeable": "unknown"}, nil, "waiting: forge has not reported mergeable"},
		{"mergeability not recorded", map[string]any{"mergeable": nil}, nil, "waiting: forge has not reported mergeable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.goal([]string{"a"})
			f.publish("g1/a", "main", prURL("12"))
			smRecord(f, "g1/a", tc.fields)
			it := smMerge(t, f, Options{KeeperWork: tc.work}, "g1/a")
			if it.What != tc.want || !it.Info || it.Command != "" || it.Key != "" || it.Mergeable {
				t.Errorf("item = %+v, want an informational %q without command", it, tc.want)
			}
		})
	}
}

func TestMergeItemIgnoresFinishedCIFix(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prURL("12"))
	smRecord(f, "g1/a", nil)
	work := []store.KeeperWork{{Kind: store.KeeperWorkCIFix, TaskID: "g1/a", State: store.KeeperWorkDone},
		{Kind: store.KeeperWorkCIFix, TaskID: "g1/z", State: store.KeeperWorkRunning}}
	if it := smMerge(t, f, Options{KeeperWork: work}, "g1/a"); it.What != "review and merge" || it.Info {
		t.Errorf("item = %+v, want review and merge", it)
	}
}

func TestMergeItemOfStackedPRWaitsForUnlandedParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", prURL("11"))
	f.publish("g1/b", "review/g1/a", prURL("12"))
	smRecord(f, "g1/a", map[string]any{"state": "pending"})
	smRecord(f, "g1/b", nil)
	it := smMerge(t, f, Options{}, "g1/b")
	if it.What != "waiting: parent g1/a (#11) to land" || !it.Info || it.Command != "" || it.Key != "" || it.Mergeable ||
		len(it.WaitsFor) != 1 || it.WaitsFor[0] != "g1/a" {
		t.Errorf("item = %+v, want an informational wait for g1/a (#11) keeping WaitsFor", it)
	}
}

func TestWaitingMergesLeaveBlockedFailedAndPlanItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"})
	f.publish("g1/a", "main", prURL("12"))
	smRecord(f, "g1/a", map[string]any{"draft": true})
	f.stop("g1/b", store.TaskBlocked, "conflict")
	f.stop("g1/c", store.TaskFailed, "attempts exhausted")
	f.draft("next", []string{"x"})
	items, err := Compute(f.ctx, f.s, Options{Base: "main"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	got := map[string]Item{}
	for _, it := range items {
		got[it.Kind+" "+it.TaskID] = it
	}
	for _, k := range []string{KindDecide + " g1/b", KindDecide + " g1/c", KindApprovePlan + " "} {
		if it, ok := got[k]; !ok || it.Info || it.Command == "" {
			t.Errorf("%s = %+v (listed %v), want an item with a command", k, it, ok)
		}
	}
	if it := got[KindMerge+" g1/a"]; !it.Info || it.Command != "" {
		t.Errorf("merge g1/a = %+v, want informational", it)
	}
}
