package store

import (
	"context"
	"testing"
	"time"
)

func TestKeeperWatchOwnerLiveJudgedForStoppedAndRunningRows(t *testing.T) {
	t.Parallel()
	s := tkwOpen(t, "", map[int]bool{20: true, 40: true})
	running := tkwStart(t, s, 10, "/repo", "g1", fixed)
	dead := tkwStart(t, s, 20, "/repo", "g2", fixed)
	stopped := tkwStart(t, s, 30, "/repo", "g3", fixed)
	stoppedDead := tkwStart(t, s, 40, "/repo", "g4", fixed)
	for _, id := range []int64{stopped, stoppedDead} {
		if err := s.StopKeeperWatch(context.Background(), id, fixed.Add(time.Hour), "interrupted"); err != nil {
			t.Fatalf("StopKeeperWatch: %v", err)
		}
	}
	ws := tkwByID(t, s)
	for _, c := range []struct {
		name        string
		id          int64
		owner, live bool
	}{
		{"running, live process", running, true, true},
		{"running, dead process", dead, false, false},
		{"stopped, live process", stopped, true, false},
		{"stopped, dead process", stoppedDead, false, false},
	} {
		if w := ws[c.id]; w.OwnerLive != c.owner || w.Live != c.live {
			t.Errorf("%s: OwnerLive=%v Live=%v, want %v %v", c.name, w.OwnerLive, w.Live, c.owner, c.live)
		}
	}
}
