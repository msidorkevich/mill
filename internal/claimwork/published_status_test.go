package claimwork

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestWithClaimCountsPublishedStatusesAsOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		read, now string
		runs      bool
	}{
		{store.TaskPublished, store.TaskPublished, true},
		{store.TaskPublished, store.TaskCIGreen, true},
		{store.TaskPublished, store.TaskCIRed, true},
		{store.TaskCIGreen, store.TaskCIRed, true},
		{store.TaskCIRed, store.TaskPublished, true},
		{store.TaskPublished, store.TaskPending, false},
		{store.TaskPublished, store.TaskLanded, false},
		{store.TaskCIGreen, store.TaskPending, false},
		{store.TaskCIRed, store.TaskLanded, false},
		{store.TaskVerified, store.TaskCIGreen, false},
	} {
		t.Run(c.read+" to "+c.now, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := tempStore(t, "a")
			storetest.SetStatus(t, s, "a", c.read)
			storetest.SetStatus(t, s, "a", c.now)
			w := &Worker{Store: s, Claimer: store.NewClaimer("sync")}
			ran := false
			if err := w.WithClaim(ctx, "a", c.read, func() error { ran = true; return nil }); err != nil {
				t.Fatal(err)
			}
			if ran != c.runs {
				t.Errorf("fn ran: %v, want %v", ran, c.runs)
			}
			if held, err := s.HoldsClaim(ctx, w.Claimer, "a"); err != nil || held {
				t.Errorf("claim held after WithClaim: %v, %v; want it released", held, err)
			}
		})
	}
}
