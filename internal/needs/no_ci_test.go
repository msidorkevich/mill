package needs

import (
	"strings"
	"testing"
	"time"
)

// noCIPushed is when the fixture store records the publish (its fixed clock).
var noCIPushed = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

const noCIGrace = 10 * time.Minute

// noCICompute computes the items as of now with the CI start grace.
func noCICompute(f *fixture, now time.Time) []Item {
	f.t.Helper()
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true,
		Now: func() time.Time { return now }, CIStartGrace: noCIGrace})
	if err != nil {
		f.t.Fatalf("Compute: %v", err)
	}
	return got
}

func noCIItems(items []Item, kind string) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == kind {
			out = append(out, it)
		}
	}
	return out
}

func TestNoCIItemAfterGraceNeedsRepublish(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	got := noCIItems(noCICompute(f, noCIPushed.Add(time.Hour)), KindNoCI)
	if len(got) != 1 {
		t.Fatalf("no-ci items = %+v, want one", got)
	}
	it := got[0]
	if it.What != "no CI run since the push at abc (1h0m0s)" || it.Command != "mill task republish g1/a" || it.Info {
		t.Errorf("item = %+v, want a Needs You item with the republish command", it)
	}
	if n := len(noCIItems(noCICompute(f, noCIPushed.Add(time.Hour)), KindMerge)); n != 0 {
		t.Errorf("merge items = %d, want none beside the no-ci item", n)
	}
}

func TestNoCIWithinGraceStaysWaiting(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "")
	items := noCICompute(f, noCIPushed.Add(noCIGrace/2))
	if n := len(noCIItems(items, KindNoCI)); n != 0 {
		t.Errorf("no-ci items = %d within the grace, want 0", n)
	}
	m := noCIItems(items, KindMerge)
	if len(m) != 1 || !m[0].Info || !strings.Contains(m[0].What, "waiting: CI running at abc") {
		t.Errorf("merge items = %+v, want one informational waiting: CI running", m)
	}
}

func TestNoCIAbsentWhenCIRecordedAtPublishedSha(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"pending", "success", "failure"} {
		f := newFixture(t)
		f.goal([]string{"a"})
		f.publish("g1/a", "main", "")
		nmcRecord(f, "g1/a", state)
		if got := noCIItems(noCICompute(f, noCIPushed.Add(time.Hour)), KindNoCI); len(got) != 0 {
			t.Errorf("%s: no-ci items = %+v, want none", state, got)
		}
	}
}
