package needs

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

const fixNothingNote = "CI fixer found nothing to change"

// fixNothingEvent records a keeper CI fix event of g1/a for the ci-status event seq.
func fixNothingEvent(f *fixture, kind string, seq int64) {
	f.t.Helper()
	g, _ := store.SplitTaskID("g1/a")
	if _, err := f.s.AppendEvent(f.ctx, kind, g, "g1/a", map[string]any{"seq": seq, "sha": "abc"}); err != nil {
		f.t.Fatal(err)
	}
}

// fixNothingSeq is the seq of the latest ci-status event of g1/a.
func fixNothingSeq(f *fixture) int64 {
	f.t.Helper()
	rec, found, err := cistatus.Latest(f.ctx, f.s, "g1/a")
	if err != nil || !found {
		f.t.Fatalf("Latest = %v, %v", found, err)
	}
	return rec.Seq
}

func TestFixNothingNotedOnMergeItemUntilNewerCIStatus(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	f.ci("g1/a", "failure")
	check := func(step string, want bool) {
		t.Helper()
		got := f.compute()
		if len(got) != 1 || got[0].Kind != KindMerge || strings.Contains(got[0].What, fixNothingNote) != want {
			t.Fatalf("%s: Compute = %+v, want one merge item with note %v", step, got, want)
		}
	}
	seq := fixNothingSeq(f)
	fixNothingEvent(f, "ci-fix-started", seq)
	check("fix started", false)
	fixNothingEvent(f, "ci-fix-nothing", seq)
	check("fixer changed nothing", true)
	f.ci("g1/a", "success")
	check("newer CI status", false)
}
