package notify

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

func TestBaseRedItemIsDeliveredOncePerRedHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "a")
	cfg := f.config(f.hookScript(""))
	opts := Options{Needs: needs.Options{Base: "main", AutoPublish: true, Root: f.root}}
	f.deliver(f.s, cfg, opts) // on_event just set: records the current keys

	red := store.BaseCI{Branch: "main", HeadSHA: "0123456789abcdef", State: store.BaseCIRed, RunURL: "https://ci.example/run/7",
		Checks: []store.BaseCICheck{{Name: "unit", Named: true, Tests: []store.BaseCITest{{Pkg: "internal/store", Name: "TestA"}}}}}
	if _, err := f.s.RecordBaseCI(f.ctx, f.root, red); err != nil {
		t.Fatal(err)
	}
	f.deliver(f.s, cfg, opts)
	f.deliver(f.s, cfg, opts)

	var got []delivery
	for _, d := range f.deliveries() {
		if d.event == hook.EventNeedsYou && d.doc.Item != nil && d.doc.Item.Kind == needs.KindBaseRed {
			got = append(got, d)
		}
	}
	if len(got) != 1 {
		t.Fatalf("base-red delivered %d times, want 1; deliveries %+v", len(got), f.deliveries())
	}
	it := got[0].doc.Item
	if !strings.Contains(it.Text, "0123456") || !strings.Contains(it.Text, "internal/store TestA") || it.Key == "" {
		t.Errorf("item = %+v, want the head, the failing test and a key", it)
	}
}
