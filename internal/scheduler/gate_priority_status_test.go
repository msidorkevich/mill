package scheduler

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestGatePriorityFollowsTaskStatus(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status string
		want   int
	}{
		{store.TaskVerified, store.KeeperGatePriority},
		{store.TaskPublished, store.KeeperGatePriority},
		{store.TaskCIGreen, store.KeeperGatePriority},
		{store.TaskCIRed, store.KeeperGatePriority},
		{store.TaskMergeable, store.KeeperGatePriority},
		{store.TaskPending, 0},
	} {
		t.Run(c.status, func(t *testing.T) {
			t.Parallel()
			s, g := newGoal(t, task{id: "a"})
			storetest.SetStatus(t, s, g+"/a", c.status)
			got, err := (&Scheduler{Store: s}).gatePriority(context.Background(), g+"/a")
			if err != nil || got != c.want {
				t.Errorf("gatePriority = %d, %v; want %d", got, err, c.want)
			}
		})
	}
}

func TestGatePriorityOfRepositoryCommandIsZero(t *testing.T) {
	t.Parallel()
	got, err := (&Scheduler{}).gatePriority(context.Background(), "")
	if err != nil || got != 0 {
		t.Errorf("gatePriority = %d, %v; want 0", got, err)
	}
}
