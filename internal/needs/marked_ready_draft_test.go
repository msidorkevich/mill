package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// mrMarkReady records a marked-ready event of id for head.
func mrMarkReady(f *fixture, id, head string) {
	f.t.Helper()
	g, _ := store.SplitTaskID(id)
	if _, err := f.s.AppendEvent(f.ctx, "marked-ready", g, id, map[string]string{"head": head}); err != nil {
		f.t.Fatal(err)
	}
}

func TestMarkedReadyAfterDraftStatusCountsAsNotDraft(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		before string // head of a marked-ready event recorded before the status
		after  string // head of a marked-ready event recorded after the status
		want   string
	}{
		{"newer for the head", "", "abc", "review and merge"},
		{"newer for another head", "", "old", "waiting: still a draft"},
		{"older than the status", "abc", "", "waiting: still a draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.goal([]string{"a"})
			f.publish("g1/a", "main", prURL("12"))
			if tc.before != "" {
				mrMarkReady(f, "g1/a", tc.before)
			}
			smRecord(f, "g1/a", map[string]any{"draft": true})
			if tc.after != "" {
				mrMarkReady(f, "g1/a", tc.after)
			}
			it := smMerge(t, f, Options{}, "g1/a")
			if it.What != tc.want {
				t.Errorf("What = %q, want %q", it.What, tc.want)
			}
			if merge := tc.want == "review and merge"; it.Mergeable != merge || it.Info == merge {
				t.Errorf("item = %+v, want mergeable=%v", it, merge)
			}
		})
	}
}
