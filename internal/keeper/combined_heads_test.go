package keeper

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestCombinedRecordsTheHeadOfEachCheckedBranch(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b", "c"}, nil)
	if _, err := Combined(context.Background(), e.o); err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	d, ok := latestEventData(t, e, "combined-checked")
	if !ok {
		t.Fatal("no combined-checked recorded")
	}
	heads, _ := d["heads"].(map[string]any)
	if len(heads) != len(e.ids) {
		t.Fatalf("heads = %v, want one per task %v", heads, e.ids)
	}
	want := map[string]string{}
	for _, id := range e.ids {
		br, err := e.o.Store.GetBranch(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if heads[id] != br.HeadSHA {
			t.Fatalf("heads[%s] = %v, want %s", id, heads[id], br.HeadSHA)
		}
		want[id] = br.HeadSHA
	}
	base, _ := d["base"].(string)
	var s *store.Store = e.o.Store
	ok, err := s.GreenCombinedCovers(context.Background(), want, base)
	if err != nil || !ok {
		t.Fatalf("GreenCombinedCovers = %v, %v, want true", ok, err)
	}
}
