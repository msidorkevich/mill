package tui

import (
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
)

// mkMergeItems are the Needs-you items of actStore plus a merge item for g1/v.
func mkMergeItems() []needs.Item {
	return append(actItems(), needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/v", What: "review and merge PR #514 first"})
}

// mkSelectMerge focuses the Needs you pane and selects its merge item.
func mkSelectMerge(t *testing.T, r *actRig) {
	t.Helper()
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == needs.KindMerge {
			return
		}
		press(r.m, "down")
	}
	t.Fatal("no merge item in the Needs you pane")
}

func TestMergeKeyStartsSync(t *testing.T) {
	t.Parallel()
	for name, sel := range map[string]func(t *testing.T, r *actRig){
		"needs merge item": mkSelectMerge,
		"tasks":            func(t *testing.T, r *actRig) { actSelectTask(t, r, "g1/v") },
		"goals":            func(t *testing.T, r *actRig) { actSelectGoal(t, r, "g1") },
	} {
		t.Run(name, func(t *testing.T) {
			r := actModel(t, actStore(t))
			items := mkMergeItems()
			r.items.Store(&items)
			asyncSettle(r.m, r.m.poll()) // Needs changed without a store write: a tick would not recompute it
			sel(t, r)
			drain(r.m, press(r.m, "m"))
			if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], []string{"sync"}) {
				t.Errorf("starts = %q, want [[sync]]", got)
			}
		})
	}
}

func TestMergeKeyShowsSyncRefusal(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	items := mkMergeItems()
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll()) // Needs changed without a store write: a tick would not recompute it
	r.f.Script(FakeResult{Code: 1, Stderr: "mill sync: the lock is held by pid 42; wait for it to finish\n"}, "sync")
	mkSelectMerge(t, r)
	drain(r.m, press(r.m, "m"))
	v := screen(r.m)
	if !strings.Contains(v, "✗ mill sync: failed with exit code 1") {
		t.Errorf("the output panel lacks the failed sync and its exit code:\n%s", v)
	}
	if !strings.Contains(v, "mill sync: the lock is held by pid 42; wait for it to finish") {
		t.Errorf("the output panel lacks the stderr of the refusal:\n%s", v)
	}
}
