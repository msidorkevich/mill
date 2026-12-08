package scenario

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// The invariants are functions over the goal's event records (and, for trees, git reads of
// the bare remote). Each returns the violations it found, one line each; none means it holds.
// They never read syncer or keeper internals: only what the store recorded and what the
// remote holds.

// scnPushKinds are the events that push a task's branch to the remote.
var scnPushKinds = []string{"task-published", "ci-republished", "task-restacked"}

// scnLandedSeqs maps each task to the seq of its first task-landed event.
func scnLandedSeqs(evs []store.Event) map[string]int64 {
	landed := map[string]int64{}
	for _, ev := range evs {
		if _, ok := landed[ev.TaskID]; ev.Kind == "task-landed" && !ok {
			landed[ev.TaskID] = ev.Seq
		}
	}
	return landed
}

// scnData decodes the data of ev into v, or describes why it could not.
func scnData(ev store.Event, v any) string {
	if err := json.Unmarshal(ev.Data, v); err != nil {
		return fmt.Sprintf("event %d (%s of %s) has data that does not decode: %v", ev.Seq, ev.Kind, ev.TaskID, err)
	}
	return ""
}

// scnInvNoPushAfterLand is invariant 1: no task-published, ci-republished or task-restacked
// push to the branch of a task after its task-landed event.
func scnInvNoPushAfterLand(evs []store.Event) []string {
	landed := scnLandedSeqs(evs)
	var out []string
	for _, ev := range evs {
		at, ok := landed[ev.TaskID]
		if !ok || ev.Seq <= at {
			continue
		}
		for _, k := range scnPushKinds {
			if ev.Kind == k {
				out = append(out, fmt.Sprintf("invariant 1: %s event %d pushes %s after its task-landed event %d", ev.Kind, ev.Seq, ev.TaskID, at))
			}
		}
	}
	return out
}

// scnInvPublishedTrees is invariant 2: the tree of every published sha (read from the remote
// with tree) equals the tree of an earlier task-gate event of that task. A tree that cannot be
// read is a violation: the invariant cannot decide, so it does not hold.
func scnInvPublishedTrees(evs []store.Event, tree func(sha string) (string, error)) []string {
	gated := map[string]map[string]bool{} // task -> trees gated so far
	var out []string
	for _, ev := range evs {
		switch ev.Kind {
		case "task-gate":
			var d struct {
				Tree string `json:"tree"`
			}
			if msg := scnData(ev, &d); msg != "" {
				out = append(out, "invariant 2: "+msg)
				continue
			}
			if d.Tree == "" {
				continue
			}
			if gated[ev.TaskID] == nil {
				gated[ev.TaskID] = map[string]bool{}
			}
			gated[ev.TaskID][d.Tree] = true
		case "task-published":
			var d struct {
				SHA string `json:"sha"`
			}
			if msg := scnData(ev, &d); msg != "" {
				out = append(out, "invariant 2: "+msg)
				continue
			}
			tr, err := tree(d.SHA)
			if err != nil {
				out = append(out, fmt.Sprintf("invariant 2: read the tree of %s, published by event %d of %s: %v", d.SHA, ev.Seq, ev.TaskID, err))
				continue
			}
			if !gated[ev.TaskID][tr] {
				out = append(out, fmt.Sprintf("invariant 2: event %d published %s of %s with tree %s, which no earlier task-gate event of the task gated (gated: %s)",
					ev.Seq, d.SHA, ev.TaskID, tr, scnKeys(gated[ev.TaskID])))
			}
		}
	}
	return out
}

// scnInvNoBlockAfterLand is invariant 3: no task-status blocked event for a task after it
// landed, and no task that is now both landed (it has a task-landed event) and blocked (its
// latest task-status event is blocked).
func scnInvNoBlockAfterLand(evs []store.Event) []string {
	landed := scnLandedSeqs(evs)
	latest := map[string]string{}
	var out []string
	for _, ev := range evs {
		if ev.Kind != "task-status" {
			continue
		}
		var d struct {
			Status string `json:"status"`
		}
		if msg := scnData(ev, &d); msg != "" {
			out = append(out, "invariant 3: "+msg)
			continue
		}
		latest[ev.TaskID] = d.Status
		if at, ok := landed[ev.TaskID]; ok && ev.Seq > at && d.Status == store.TaskBlocked {
			out = append(out, fmt.Sprintf("invariant 3: task-status event %d blocks %s after its task-landed event %d", ev.Seq, ev.TaskID, at))
		}
	}
	for _, id := range scnKeysOf(latest) {
		if _, ok := landed[id]; ok && latest[id] == store.TaskBlocked {
			out = append(out, fmt.Sprintf("invariant 3: %s is both landed and blocked", id))
		}
	}
	return out
}

// scnPass is a sync, keeper pass or merge check the runner ran: its step number, the tasks
// whose pull requests the forge had merged before it started, and the seq of the last event
// when it ended.
type scnPass struct {
	Step   int
	Name   string
	Merged []string
	EndSeq int64
}

// scnInvMergedLanded is invariant 4: every pull request the forge merged before a pass started
// has a task-landed event by the end of that pass, and every goal whose tasks (all of tasks
// of that goal) are all landed or dropped by the end of a pass has a goal-status landed event
// by then.
func scnInvMergedLanded(evs []store.Event, tasks []string, passes []scnPass) []string {
	var out []string
	for _, p := range passes {
		landed, dropped, goalLanded := map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, ev := range evs {
			if ev.Seq > p.EndSeq {
				break
			}
			switch ev.Kind {
			case "task-landed":
				landed[ev.TaskID] = true
			case "task-status", "goal-status":
				var d struct {
					Status string `json:"status"`
				}
				if msg := scnData(ev, &d); msg != "" {
					out = append(out, "invariant 4: "+msg)
					continue
				}
				if ev.Kind == "goal-status" && ev.TaskID == "" {
					goalLanded[ev.GoalID] = d.Status == store.GoalLanded
				} else if ev.Kind == "task-status" {
					dropped[ev.TaskID] = d.Status == store.TaskDropped
				}
			}
		}
		for _, id := range p.Merged {
			if !landed[id] {
				out = append(out, fmt.Sprintf("invariant 4: the forge merged the pull request of %s before step %d (%s), but %s has no task-landed event after it",
					id, p.Step, p.Name, id))
			}
		}
		finished := map[string]bool{}
		for _, id := range tasks {
			g, _ := store.SplitTaskID(id)
			if _, ok := finished[g]; !ok {
				finished[g] = true
			}
			finished[g] = finished[g] && (landed[id] || dropped[id])
		}
		for _, g := range scnKeysOf(finished) {
			if finished[g] && !goalLanded[g] {
				out = append(out, fmt.Sprintf("invariant 4: every task of goal %s is landed or dropped after step %d (%s), but the goal has no goal-status landed event",
					g, p.Step, p.Name))
			}
		}
	}
	return out
}

// scnInvKeeperPassErrors is invariant 5: no keeper.Pass call returned an error. A race (state
// changed under the pass) must be handled by the pass, so any error is a violation and its
// message is in the report. Only the harness's own note that an armed merge never ran is not
// the pass's error.
func scnInvKeeperPassErrors(steps []scnStep) []string {
	var out []string
	for i, st := range steps {
		if st.Name != "keeperPass" {
			continue
		}
		if err := scnWithoutArmedNotRun(st.Err); err != nil {
			out = append(out, fmt.Sprintf("invariant 5: step %d keeper.Pass returned an error: %v", i+1, err))
		}
	}
	return out
}

// scnWithoutArmedNotRun returns err without scnErrArmedNotRun, which only says the armed merge
// of mergeDuringRecheck never ran (the pass re-checked nothing): nil when nothing else is left.
func scnWithoutArmedNotRun(err error) error {
	if err == nil || err == scnErrArmedNotRun {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var rest []error
		for _, e := range j.Unwrap() {
			if e = scnWithoutArmedNotRun(e); e != nil {
				rest = append(rest, e)
			}
		}
		return errors.Join(rest...)
	}
	return err
}

func scnKeys(m map[string]bool) string {
	if len(m) == 0 {
		return "none"
	}
	return strings.Join(scnKeysOf(m), ", ")
}

func scnKeysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// scnEv is a hand-made event record.
func scnEv(t *testing.T, seq int64, kind, goal, task string, data any) store.Event {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return store.Event{Seq: seq, Kind: kind, GoalID: goal, TaskID: task, Data: raw}
}

// scnWant fails unless got has exactly n violations, each containing want.
func scnWant(t *testing.T, name string, got []string, n int, want string) {
	t.Helper()
	if len(got) != n {
		t.Errorf("%s: %d violations, want %d: %q", name, len(got), n, got)
		return
	}
	for _, v := range got {
		if !strings.Contains(v, want) {
			t.Errorf("%s: violation %q does not mention %q", name, v, want)
		}
	}
}

func TestScenarioInvariantsCatchViolations(t *testing.T) {
	const g, a, b = "g", "g/a", "g/b"
	ev := func(seq int64, kind, task string, data any) store.Event {
		goal := g
		if kind == "task-gate" {
			goal = ""
		}
		return scnEv(t, seq, kind, goal, task, data)
	}
	status := func(seq int64, task, st string) store.Event {
		return ev(seq, "task-status", task, map[string]string{"status": st})
	}
	landed := func(seq int64, task string) store.Event {
		return ev(seq, "task-landed", task, map[string]string{"method": "merge", "commit": "m"})
	}
	gate := func(seq int64, task, tree string) store.Event {
		return ev(seq, "task-gate", task, map[string]any{"attempt": 1, "head": "h", "tree": tree})
	}
	published := func(seq int64, task, sha string) store.Event {
		return ev(seq, "task-published", task, map[string]string{"sha": sha})
	}
	goalStatus := func(seq int64, st string) store.Event {
		return scnEv(t, seq, "goal-status", g, "", map[string]string{"status": st})
	}
	// A clean history: a and b gated, published, merged and landed, then the goal landed.
	clean := []store.Event{
		gate(1, a, "ta"), published(2, a, "sa"), gate(3, b, "tb"), published(4, b, "sb"),
		ev(5, "task-restacked", b, map[string]string{"onto": "master"}), status(6, a, store.TaskBlocked),
		status(7, a, store.TaskPublished), landed(8, a), status(9, a, store.TaskLanded),
		landed(10, b), status(11, b, store.TaskLanded), goalStatus(12, store.GoalLanded),
	}
	trees := map[string]string{"sa": "ta", "sb": "tb", "sx": "tx"}
	tree := func(sha string) (string, error) {
		if tr, ok := trees[sha]; ok {
			return tr, nil
		}
		return "", fmt.Errorf("no commit %s", sha)
	}
	tasks := []string{a, b}
	cleanPasses := []scnPass{{Step: 3, Name: "sync", Merged: []string{a}, EndSeq: 9}, {Step: 5, Name: "keeperPass", Merged: []string{a, b}, EndSeq: 12}}

	t.Run("clean", func(t *testing.T) {
		scnWant(t, "invariant 1", scnInvNoPushAfterLand(clean), 0, "")
		scnWant(t, "invariant 2", scnInvPublishedTrees(clean, tree), 0, "")
		scnWant(t, "invariant 3", scnInvNoBlockAfterLand(clean), 0, "")
		scnWant(t, "invariant 4", scnInvMergedLanded(clean, tasks, cleanPasses), 0, "")
		scnWant(t, "invariant 5", scnInvKeeperPassErrors([]scnStep{{Name: "mergePR a"}, {Name: "keeperPass"},
			{Name: "keeperPass", Err: errors.Join(scnErrArmedNotRun)}, {Name: "sync", Err: errors.New("sync is not a keeper pass")}}), 0, "")
	})

	t.Run("pushAfterLand", func(t *testing.T) {
		for _, kind := range scnPushKinds {
			evs := append(append([]store.Event{}, clean...), ev(13, kind, a, map[string]string{"sha": "sa"}))
			scnWant(t, kind, scnInvNoPushAfterLand(evs), 1, kind+" event 13 pushes g/a after its task-landed event 8")
		}
	})

	t.Run("publishedTreeNotGated", func(t *testing.T) {
		// sx's tree tx was never gated for a.
		evs := append(append([]store.Event{}, clean[:8]...), published(13, a, "sx"))
		scnWant(t, "ungated tree", scnInvPublishedTrees(evs, tree), 1, "event 13 published sx of g/a with tree tx")
		// b's tree was gated, but only after it was published.
		late := []store.Event{published(1, b, "sb"), gate(2, b, "tb")}
		scnWant(t, "gate after publish", scnInvPublishedTrees(late, tree), 1, "event 1 published sb of g/b")
		// a gate of another task does not count.
		other := []store.Event{gate(1, a, "tb"), published(2, b, "sb")}
		scnWant(t, "gate of another task", scnInvPublishedTrees(other, tree), 1, "event 2 published sb of g/b")
		// A tree the remote cannot give fails the check instead of passing it.
		missing := []store.Event{gate(1, a, "ta"), published(2, a, "gone")}
		scnWant(t, "unreadable tree", scnInvPublishedTrees(missing, tree), 1, "read the tree of gone")
	})

	t.Run("blockedAfterLand", func(t *testing.T) {
		evs := append(append([]store.Event{}, clean...), status(13, a, store.TaskBlocked))
		got := scnInvNoBlockAfterLand(evs)
		scnWant(t, "blocked event after landing", got[:1], 1, "task-status event 13 blocks g/a after its task-landed event 8")
		scnWant(t, "landed and blocked", got[1:], 1, "g/a is both landed and blocked")
		// Blocked before landing, and the landing never changed the status: landed and blocked.
		stuck := []store.Event{status(1, a, store.TaskBlocked), landed(2, a)}
		scnWant(t, "landed while blocked", scnInvNoBlockAfterLand(stuck), 1, "g/a is both landed and blocked")
	})

	t.Run("mergedNotLanded", func(t *testing.T) {
		// b's pull request was merged before the sync at step 3, which ended at seq 9: b had
		// not landed by then (its task-landed event is seq 10).
		passes := []scnPass{{Step: 3, Name: "sync", Merged: []string{a, b}, EndSeq: 9}}
		scnWant(t, "merged pull request", scnInvMergedLanded(clean, tasks, passes), 1, "merged the pull request of g/b before step 3 (sync)")
		// Every task landed by the end of the pass, but the goal did not.
		noGoal := clean[:11]
		passes = []scnPass{{Step: 4, Name: "mergeCheck", Merged: []string{a, b}, EndSeq: 11}}
		scnWant(t, "goal not landed", scnInvMergedLanded(noGoal, tasks, passes), 1, "every task of goal g is landed or dropped after step 4 (mergeCheck)")
		// A dropped task counts as finished.
		dropped := []store.Event{landed(1, a), status(2, b, store.TaskDropped)}
		passes = []scnPass{{Step: 2, Name: "keeperPass", Merged: []string{a}, EndSeq: 2}}
		scnWant(t, "goal with a dropped task", scnInvMergedLanded(dropped, tasks, passes), 1, "every task of goal g is landed or dropped")
		// A goal that landed and then changed status again is not landed.
		reopened := append(append([]store.Event{}, clean...), goalStatus(13, store.GoalRunning))
		passes = []scnPass{{Step: 6, Name: "sync", Merged: []string{a, b}, EndSeq: 13}}
		scnWant(t, "goal reopened", scnInvMergedLanded(reopened, tasks, passes), 1, "the goal has no goal-status landed event")
	})

	t.Run("keeperPassError", func(t *testing.T) {
		race := errors.New("g/b changed under the pass: it is published, not verified")
		steps := []scnStep{{Name: "mergeDuringRecheck a"}, {Name: "keeperPass", Err: errors.Join(race, scnErrArmedNotRun)}}
		scnWant(t, "keeper error", scnInvKeeperPassErrors(steps), 1, "step 2 keeper.Pass returned an error: "+race.Error())
		other := []scnStep{{Name: "keeperPass", Err: fmt.Errorf("fetch: %w", errors.New("no remote"))}}
		scnWant(t, "any keeper error", scnInvKeeperPassErrors(other), 1, "fetch: no remote")
	})
}
