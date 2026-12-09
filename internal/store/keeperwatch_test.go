package store

import (
	"context"
	"testing"
	"time"
)

func TestDeleteKeeperWatchRemovesTheRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tkwOpen(t, "", nil)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	id, err := s.StartKeeperWatch(ctx, NewClaimer("run"), "/repo", "g1", at)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 { // deleting a record already gone is no error
		if err := s.DeleteKeeperWatch(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	ws, err := s.KeeperWatches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 0 {
		t.Errorf("keeper watches = %+v, want none", ws)
	}
}
