package needs

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// computeWith runs Compute with opts on base main and auto-publish.
func computeWith(t *testing.T, f *fixture, opts Options) []Item {
	t.Helper()
	opts.Base, opts.AutoPublish = "main", true
	got, err := Compute(f.ctx, f.s, opts)
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	return got
}

func ofKind(items []Item, kind string) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func TestStuckRunningTaskWithoutLiveClaim(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	f.status("g1/a", store.TaskRunning)
	f.status("g1/b", store.TaskRunning)
	got := ofKind(computeWith(t, f, Options{LiveClaim: func(id string) bool { return id == "g1/b" }}), KindStuck)
	if len(got) != 1 {
		t.Fatalf("stuck items = %+v, want one for g1/a", got)
	}
	it := got[0]
	if it.TaskID != "g1/a" || it.GoalID != "g1" || it.What != "stuck: no run is working on it" ||
		it.Command != "mill run g1" || it.Key != "R" {
		t.Errorf("stuck item = %+v, want g1/a \"stuck: no run is working on it\" with mill run g1 and key R", it)
	}
}

func TestStuckNotListedForClaimedTaskOrUncheckedClaims(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskRunning)
	if got := ofKind(computeWith(t, f, Options{LiveClaim: func(string) bool { return true }}), KindStuck); len(got) != 0 {
		t.Errorf("with a live claim stuck items = %+v, want none", got)
	}
	if got := ofKind(computeWith(t, f, Options{}), KindStuck); len(got) != 0 {
		t.Errorf("without LiveClaim stuck items = %+v, want none", got)
	}
}

func TestStaleMergesByAgeOfTheMergeCheck(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prURL("514"))
	for name, tc := range map[string]struct {
		opts Options
		want string
	}{
		"6 minutes old":  {opts: Options{Now: clock, MergeChecked: true, MergeCheckedAt: now.Add(-6 * time.Minute)}, want: "merges last checked 6 minutes ago"},
		"4 minutes old":  {opts: Options{Now: clock, MergeChecked: true, MergeCheckedAt: now.Add(-4 * time.Minute)}},
		"never checked":  {opts: Options{Now: clock}, want: "merges never checked"},
		"no clock given": {opts: Options{MergeChecked: true, MergeCheckedAt: now.Add(-time.Hour)}},
	} {
		got := ofKind(computeWith(t, f, tc.opts), KindStaleMerges)
		if tc.want == "" {
			if len(got) != 0 {
				t.Errorf("%s: stale-merges items = %+v, want none", name, got)
			}
			continue
		}
		if len(got) != 1 || got[0].GoalID != "g1" || got[0].What != tc.want ||
			got[0].Command != "mill run g1" || got[0].Key != "R" {
			t.Errorf("%s: stale-merges items = %+v, want one g1 %q with mill run g1 and key R", name, got, tc.want)
		}
	}
}

func TestStaleMergesListedForHookFailedItems(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.hookRun("g1/a", "publish", 1, false, "boom")
	got := ofKind(computeWith(t, f, Options{Now: func() time.Time { return now }}), KindStaleMerges)
	if len(got) != 1 || got[0].What != "merges never checked" {
		t.Fatalf("stale-merges items = %+v, want one \"merges never checked\"", got)
	}
}

func TestStaleMergesNotListedWithoutOpenPRs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	f := newFixture(t)
	f.goal([]string{"a"})
	got := computeWith(t, f, Options{Now: func() time.Time { return now }, MergeChecked: true, MergeCheckedAt: now.Add(-time.Hour)})
	if s := ofKind(got, KindStaleMerges); len(s) != 0 {
		t.Fatalf("stale-merges items = %+v, want none without open PRs", s)
	}
}

func TestStaleMergesListedBeforeMergeItems(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prURL("514"))
	got := computeWith(t, f, Options{Now: func() time.Time { return now }})
	if len(got) != 2 || got[0].Kind != KindStaleMerges || got[1].Kind != KindMerge {
		t.Fatalf("Compute = %+v, want the stale-merges item, then the merge item", got)
	}
}

func TestNotesPRItemsFollowTheGoalItems(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	got := computeWith(t, f, Options{Forge: "GitHub", NotesPRs: []NotesPR{
		{Number: 700, Branch: "mill/notes", URL: prURL("700"), Title: "Notes"},
		{Number: 701, Branch: "mill/notes-2", URL: prURL("701"), Title: "More notes"},
	}})
	if len(got) != 3 || got[0].Kind != KindRunGoal {
		t.Fatalf("Compute = %+v, want the run-goal item, then two notes PR items", got)
	}
	for i, n := range []int{700, 701} {
		it := got[i+1]
		line := it.Subject() + " — " + it.What
		want := "notes PR #" + strconv.Itoa(n) + " — merge when ready"
		if it.Kind != KindNotesPR || it.GoalID != "" || line != want ||
			it.Command != "merge #"+strconv.Itoa(n)+" on GitHub" || it.PRURL != prURL(strconv.Itoa(n)) {
			t.Errorf("item %d = %+v (%q), want %q with merge #%d on GitHub and its URL", i+1, it, line, want, n)
		}
	}
}

func TestNotesPRWithUnknownForge(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	got := computeWith(t, f, Options{NotesPRs: []NotesPR{{Number: 9, URL: prURL("9")}}})
	if len(got) != 1 || got[0].Command != "merge #9 on the forge" {
		t.Fatalf("Compute = %+v, want one notes PR item with merge #9 on the forge", got)
	}
}

func TestForgeActionNamesThePRAndTheForge(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"}, []string{"e"}, []string{"g", "e"})
	f.publish("g1/a", "main", prURL("514"))
	f.publish("g1/b", "review/g1/a", prURL("515"))
	f.publish("g1/e", "main", "")
	f.publish("g1/g", "review/g1/e", "")
	for forge, want := range map[string]map[string]string{
		"GitHub": {"g1/a": "merge #514 on GitHub", "g1/b": "merge #514 on GitHub first",
			"g1/e": "merge the PR on GitHub", "g1/g": "merge the PR on GitHub first"},
		"Bitbucket": {"g1/a": "merge #514 on Bitbucket", "g1/b": "merge #514 on Bitbucket first",
			"g1/e": "merge the PR on Bitbucket", "g1/g": "merge the PR on Bitbucket first"},
		"": {"g1/a": "merge #514 on the forge", "g1/b": "merge #514 on the forge first",
			"g1/e": "merge the PR on the forge", "g1/g": "merge the PR on the forge first"},
	} {
		got := map[string]string{}
		for _, it := range ofKind(computeWith(t, f, Options{Forge: forge}), KindMerge) {
			got[it.TaskID] = it.Command
			if strings.Contains(it.Command, "mill sync") || it.Key != "m" {
				t.Errorf("%q: %s command %q key %q, want a forge action with key m", forge, it.TaskID, it.Command, it.Key)
			}
		}
		for id, w := range want {
			if got[id] != w {
				t.Errorf("forge %q: %s command = %q, want %q", forge, id, got[id], w)
			}
		}
	}
}

func TestForgeActionStackedSkipsMergedParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"d", "a", "b"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "main", prURL("600"))
	f.publish("g1/d", "review/g1/a", prURL("603"))
	got := map[string]Item{}
	for _, it := range computeWith(t, f, Options{Forge: "GitHub", Merged: mergedTasks("g1/a")}) {
		got[it.TaskID] = it
	}
	d := got["g1/d"]
	if d.What != "waits for #599 (merged; mill lands it), #600" || d.Command != "merge #600 on GitHub first" {
		t.Fatalf("g1/d = %+v, want \"waits for #599 (merged; mill lands it), #600\" with merge #600 on GitHub first", d)
	}
}

func TestRunGoalWaitsCountsPendingTasks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c", "a"}, []string{"d"})
	f.status("g1/d", store.TaskRunning)
	f.goal([]string{"x"})
	got := ofKind(computeWith(t, f, Options{}), KindRunGoal)
	want := map[string]string{"g1": "3 tasks wait for a run", "g2": "1 task waits for a run"}
	if len(got) != 2 {
		t.Fatalf("run-goal items = %+v, want two", got)
	}
	for _, it := range got {
		if it.What != want[it.GoalID] {
			t.Errorf("%s: What = %q, want %q", it.GoalID, it.What, want[it.GoalID])
		}
	}
}
