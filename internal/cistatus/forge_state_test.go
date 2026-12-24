package cistatus_test

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
)

func TestRecordIfChangedStoresDraftAndMergeable(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	ctx := context.Background()
	sha := e.ciPublish("g1/a")
	f := false
	st := hook.Status{State: "pending", Draft: &f, Mergeable: "mergeable"}
	if ok, err := cistatus.RecordIfChanged(ctx, e.s, "g1/a", sha, st); err != nil || !ok {
		t.Fatalf("RecordIfChanged = %v, %v, want true", ok, err)
	}
	rec, found, err := cistatus.Latest(ctx, e.s, "g1/a")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if rec.Draft == nil || *rec.Draft || rec.Mergeable != "mergeable" {
		t.Errorf("Latest = draft %v mergeable %q, want false and mergeable", rec.Draft, rec.Mergeable)
	}
	if ok, err := cistatus.RecordIfChanged(ctx, e.s, "g1/a", sha, st); err != nil || ok {
		t.Errorf("identical status: RecordIfChanged = %v, %v, want false", ok, err)
	}
	tr := true
	for _, c := range []struct {
		name string
		next hook.Status
	}{
		{"draft", hook.Status{State: "pending", Draft: &tr, Mergeable: "mergeable"}},
		{"mergeable", hook.Status{State: "pending", Draft: &tr, Mergeable: "conflicting"}},
		{"draft unknown", hook.Status{State: "pending", Mergeable: "conflicting"}},
	} {
		if ok, err := cistatus.RecordIfChanged(ctx, e.s, "g1/a", sha, c.next); err != nil || !ok {
			t.Fatalf("%s change: RecordIfChanged = %v, %v, want true", c.name, ok, err)
		}
	}
	rec, _, _ = cistatus.Latest(ctx, e.s, "g1/a")
	if rec.Draft != nil || rec.Mergeable != "conflicting" {
		t.Errorf("Latest = draft %v mergeable %q, want unknown and conflicting", rec.Draft, rec.Mergeable)
	}
	if n := len(e.ciEvents(cistatus.Event, "g1/a")); n != 4 {
		t.Errorf("%d ci-status events, want 4", n)
	}
}

func TestLatestReadsOldEventAsUnknownForgeState(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	sha := e.ciPublish("g1/a")
	e.rcsRecord("g1/a", sha, "pending")
	rec, found, err := cistatus.Latest(context.Background(), e.s, "g1/a")
	if err != nil || !found {
		t.Fatal(found, err)
	}
	if rec.Draft != nil || rec.Mergeable != "unknown" {
		t.Errorf("Latest = draft %v mergeable %q, want unknown and \"unknown\"", rec.Draft, rec.Mergeable)
	}
}
