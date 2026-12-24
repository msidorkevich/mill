package tui

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// terminalGoalStore records the goals whose tasks GoalTasks read.
type terminalGoalStore struct {
	*store.Store
	mu    sync.Mutex
	reads []string
}

func (s *terminalGoalStore) GoalTasks(ctx context.Context, id string) ([]store.Task, error) {
	s.mu.Lock()
	s.reads = append(s.reads, id)
	s.mu.Unlock()
	return s.Store.GoalTasks(ctx, id)
}

// terminalGoalTake returns the goals read since the last call.
func (s *terminalGoalStore) terminalGoalTake() map[string]bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]bool{}
	for _, id := range s.reads {
		out[id] = true
	}
	s.reads = nil
	return out
}

// terminalGoalSetup seeds a landed, a dropped and an active goal (two tasks each) and settles
// the first read. The store's clock advances on every call, so every write changes updated_at.
func terminalGoalSetup(t *testing.T) (*Model, *terminalGoalStore, []string) {
	t.Helper()
	now := clock
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time {
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ids := bulkReadSeed(t, st, 2, 2, 2)
	ctx := context.Background()
	if err := st.SetGoalStatus(ctx, ids[0], store.GoalLanded, "landed"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetGoalStatus(ctx, ids[1], store.TaskDropped, "dropped"); err != nil {
		t.Fatal(err)
	}
	cs := &terminalGoalStore{Store: st}
	// The landed and dropped goals are listed only with ShowClosed; these tests read them.
	m := New(Options{Store: cs, Now: func() time.Time { return clock }, ShowClosed: true})
	asyncTick(m, clock)
	if got := cs.terminalGoalTake(); len(got) != 3 {
		t.Fatalf("the first read read the tasks of %v, want all 3 goals", got)
	}
	return m, cs, ids
}

func TestTerminalGoalNotReadAgainWhenUnchanged(t *testing.T) {
	m, cs, ids := terminalGoalSetup(t)
	// A write to the active goal moves the change token.
	if err := cs.Store.SetTaskStatus(context.Background(), ids[2]+"/t0", store.TaskBlocked, "", "wait"); err != nil {
		t.Fatal(err)
	}
	before := m.snap
	asyncTick(m, clock.Add(time.Second))
	got := cs.terminalGoalTake()
	if len(got) != 1 || !got[ids[2]] {
		t.Errorf("the second read read the tasks of %v, want only the active goal %s", got, ids[2])
	}
	for _, id := range ids[:2] {
		if n := len(m.snap.Tasks[id]); n != 2 {
			t.Errorf("goal %s shows %d tasks, want 2", id, n)
		}
	}
	if before.Tasks[ids[2]][0].Status == m.snap.Tasks[ids[2]][0].Status {
		t.Errorf("the active goal's task change did not show")
	}
}

func TestTerminalGoalReadAgainWhenItsTasksChange(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name   string
		change func(s *store.Store, id string) error
		check  func(m *Model, id string) bool
	}{
		{"task", func(s *store.Store, id string) error {
			return s.SetTaskStatus(ctx, id+"/t1", store.TaskBlocked, "", "changed reason")
		}, func(m *Model, id string) bool { return m.snap.Tasks[id][1].Status == store.TaskBlocked }},
		{"goal", func(s *store.Store, id string) error {
			return s.SetGoalStatus(ctx, id, store.GoalLanded, "again")
		}, func(m *Model, id string) bool {
			for _, g := range m.snap.Goals {
				if g.ID == id {
					return g.Reason == "again"
				}
			}
			return false
		}},
	} {
		for gi, kind := range []string{"landed", "dropped"} {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				m, cs, ids := terminalGoalSetup(t)
				id := ids[gi]
				if kind == "dropped" && tc.name == "goal" {
					tc.change = func(s *store.Store, id string) error {
						return s.SetGoalStatus(ctx, id, store.TaskDropped, "again")
					}
				}
				if err := tc.change(cs.Store, id); err != nil {
					t.Fatal(err)
				}
				asyncTick(m, clock.Add(time.Second))
				got := cs.terminalGoalTake()
				if !got[id] {
					t.Errorf("the read after the change read the tasks of %v, want %s among them", got, id)
				}
				if !tc.check(m, id) {
					t.Errorf("the change to %s does not show", id)
				}
			})
		}
	}
}
