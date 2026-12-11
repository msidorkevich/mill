package reconcile_test

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

const tip = "basetip0000"

// snap builds a snapshot of one goal g whose plan order is the order of tasks.
func snap(tasks ...reconcile.Task) reconcile.Snapshot {
	s := reconcile.Snapshot{Base: "main", BaseTip: tip, Remote: "origin", Tasks: map[string]reconcile.Task{}}
	g := reconcile.Goal{ID: "g"}
	for _, t := range tasks {
		s.Tasks[t.ID] = t
		g.Order = append(g.Order, t.ID)
	}
	s.Goals = []reconcile.Goal{g}
	return s
}

// task is a task with branch mill/<id> on base, head head.
func task(id, status, base, head string, deps ...string) reconcile.Task {
	return reconcile.Task{ID: id, Status: status, Deps: deps,
		Branch: reconcile.Branch{Name: "mill/" + id, Base: base, BaseSHA: "b-" + id, HeadSHA: head}}
}

func published(t reconcile.Task, ref, sha string) reconcile.Task {
	t.Branch.PublishedRef, t.Branch.PublishedSHA = ref, sha
	return t
}

func merged(t reconcile.Task) reconcile.Task {
	t.Merge = reconcile.Merge{Method: "ancestor", Commit: "m-" + t.ID}
	return t
}

func parent(id, status, head string, f reconcile.ParentForge) reconcile.ParentExpect {
	return reconcile.ParentExpect{ID: id, Status: status, HeadSHA: head, Forge: f}
}

// kinds is the TaskID and Kind of each action, in order.
func kinds(as []reconcile.Action) [][2]string {
	var out [][2]string
	for _, a := range as {
		out = append(out, [2]string{a.TaskID, string(a.Kind)})
	}
	return out
}

func find(t *testing.T, as []reconcile.Action, id string) reconcile.Action {
	t.Helper()
	for _, a := range as {
		if a.TaskID == id {
			return a
		}
	}
	t.Fatalf("no action for %s in %+v", id, as)
	return reconcile.Action{}
}

func TestDecideLeavesCleanBranchAlone(t *testing.T) {
	cases := []struct {
		name string
		s    reconcile.Snapshot
	}{
		{"root holding the base tip", snap(withBase(task("g/a", store.TaskVerified, "main", "ha"), true, nil))},
		{"root behind the base tip that merges cleanly", snap(withBase(task("g/a", store.TaskPublished, "main", "ha"), false, nil))},
		{"child holding its parent's head", snap(
			task("g/a", store.TaskVerified, "main", "ha"),
			withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), true))},
		{"published child published from its head on its parent's published commit", snap(
			published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha"),
			publishedOn(withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb", "g/a"), "rev/b", "hb"), true), "ha"))},
		{"landed, pending, running and failed tasks", snap(
			task("g/a", store.TaskLanded, "main", "ha"),
			task("g/b", store.TaskPending, "main", ""),
			task("g/c", store.TaskRunning, "main", "hc"),
			task("g/d", store.TaskFailed, "main", "hd"))},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := reconcile.Decide(c.s); len(got) != 0 {
				t.Fatalf("Decide = %+v, want no actions", got)
			}
		})
	}
}

func TestDecideRestacksStackedChildBehindItsParent(t *testing.T) {
	s := snap(
		withBase(task("g/a", store.TaskVerified, "main", "ha2"), true, nil),
		withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), false))
	got := reconcile.Decide(s)
	want := []reconcile.Action{{
		TaskID: "g/b", Kind: reconcile.Restack, Onto: "mill/g/a", OntoSHA: "ha2",
		Reason: "does not hold the head of its parent g/a",
		Expect: reconcile.Expect{Status: store.TaskVerified, HeadSHA: "hb",
			Parents: []reconcile.ParentExpect{parent("g/a", store.TaskVerified, "ha2", reconcile.ForgeUnknown)}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Decide =\n%+v\nwant\n%+v", got, want)
	}
}

func TestDecideRestacksConflictingAndRestackBlockedTasks(t *testing.T) {
	blocked := withBase(task("g/b", store.TaskBlocked, "main", "hb"), false, nil)
	blocked.RestackBlockedFrom = store.TaskVerified
	settled := withBase(task("g/c", store.TaskBlocked, "main", "hc"), true, nil)
	settled.RestackBlockedFrom = store.TaskPublished
	s := snap(
		withBase(task("g/a", store.TaskVerified, "main", "ha"), false, []string{"x.go"}),
		blocked, settled)
	got := reconcile.Decide(s)
	want := [][2]string{{"g/a", "restack"}, {"g/b", "restack"}, {"g/c", "gate"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
	for _, id := range []string{"g/a", "g/b"} {
		a := find(t, got, id)
		if a.Onto != "main" || a.OntoSHA != tip || a.Landed {
			t.Errorf("%s: Onto %q OntoSHA %q Landed %v, want main %s false", id, a.Onto, a.OntoSHA, a.Landed, tip)
		}
	}
	if a := find(t, got, "g/b"); a.Expect.Status != store.TaskBlocked || a.Expect.HeadSHA != "hb" {
		t.Errorf("g/b Expect = %+v, want blocked at hb", a.Expect)
	}
}

func TestDecideRestacksChildrenOfParentLandedInSamePass(t *testing.T) {
	cases := []struct {
		name   string
		parent reconcile.Task
	}{
		{"parent lands in this snapshot", merged(published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha"))},
		{"parent landed earlier", task("g/a", store.TaskLanded, "main", "ha")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := snap(c.parent,
				withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), true),
				withParent(task("g/c", store.TaskVerified, "mill/g/a", "hc", "g/a"), false))
			got := reconcile.Decide(s)
			var restacks []reconcile.Action
			for _, a := range got {
				if a.Kind == reconcile.Restack {
					restacks = append(restacks, a)
				}
			}
			if len(restacks) != 2 {
				t.Fatalf("Decide = %+v, want both children restacked", got)
			}
			for _, a := range restacks {
				if a.Onto != "main" || a.OntoSHA != tip || !a.Landed {
					t.Errorf("%s: Onto %q OntoSHA %q Landed %v, want main %s true (never the parent's branch)", a.TaskID, a.Onto, a.OntoSHA, a.Landed, tip)
				}
				if len(a.Expect.Parents) != 1 || a.Expect.Parents[0].Status != store.TaskLanded {
					t.Errorf("%s: Expect.Parents = %+v, want g/a landed", a.TaskID, a.Expect.Parents)
				}
			}
			if c.parent.Status != store.TaskLanded {
				want := [][2]string{{"g/a", "land"}, {"g/b", "restack"}, {"g/c", "restack"}}
				if !reflect.DeepEqual(kinds(got), want) {
					t.Fatalf("Decide = %v, want %v", kinds(got), want)
				}
			}
		})
	}
}

func TestDecideLandsChildMergedBeforeParent(t *testing.T) {
	s := snap(
		published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha"),
		merged(publishedOn(withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb", "g/a"), "rev/b", "hb"), false), "ha")),
		withParent(task("g/c", store.TaskVerified, "mill/g/b", "hc", "g/b"), false))
	got := reconcile.Decide(s)
	want := [][2]string{{"g/b", "land"}, {"g/c", "restack"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
	land := find(t, got, "g/b")
	wantExpect := reconcile.Expect{Status: store.TaskPublished, HeadSHA: "hb",
		Parents: []reconcile.ParentExpect{parent("g/a", store.TaskPublished, "ha", reconcile.ForgeUnknown)}}
	if !reflect.DeepEqual(land.Expect, wantExpect) {
		t.Errorf("g/b Expect = %+v, want %+v", land.Expect, wantExpect)
	}
	if c := find(t, got, "g/c"); c.Onto != "main" || !c.Landed {
		t.Errorf("g/c: Onto %q Landed %v, want main true", c.Onto, c.Landed)
	}
}

func TestDecideLandsWholeStackMergedInOneSnapshot(t *testing.T) {
	blocked := merged(published(task("g/c", store.TaskBlocked, "mill/g/b", "hc", "g/b"), "rev/c", "hc"))
	s := snap(
		merged(published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha")),
		merged(published(task("g/b", store.TaskPublished, "mill/g/a", "hb", "g/a"), "rev/b", "hb")),
		blocked,
		merged(task("g/d", store.TaskVerified, "mill/g/a", "hd", "g/a")))
	got := reconcile.Decide(s)
	want := [][2]string{{"g/a", "land"}, {"g/b", "land"}, {"g/c", "land"}, {"g/d", "land"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
}

func TestDecideWaitsForUnfinishedParent(t *testing.T) {
	for _, st := range []string{store.TaskPending, store.TaskRunning, store.TaskBlocked, store.TaskFailed} {
		t.Run(st, func(t *testing.T) {
			s := snap(
				task("g/a", st, "main", "ha"),
				withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), false))
			got := reconcile.Decide(s)
			want := []reconcile.Action{{
				TaskID: "g/b", Kind: reconcile.WaitParent,
				Reason: "dependency g/a is " + st + "; waiting for it",
				Expect: reconcile.Expect{Status: store.TaskVerified, HeadSHA: "hb",
					Parents: []reconcile.ParentExpect{parent("g/a", st, "ha", reconcile.ForgeUnknown)}},
			}}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Decide =\n%+v\nwant\n%+v", got, want)
			}
		})
	}
}

func TestDecideBlocksReviewMergedIntoLandedParent(t *testing.T) {
	cases := []struct {
		name   string
		parent reconcile.Task
	}{
		{"parent lands in this snapshot", merged(published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha"))},
		{"parent landed earlier", published(task("g/a", store.TaskLanded, "main", "ha"), "rev/a", "ha")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			child := withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb", "g/a"), "rev/b", "hb"), true)
			child.ReviewMergedInto = map[string]string{"g/a": "rev/a"}
			got := reconcile.Decide(snap(c.parent, child))
			b := find(t, got, "g/b")
			if b.Kind != reconcile.Block {
				t.Fatalf("g/b: %s, want block", b.Kind)
			}
			if want := syncer.MergedIntoLandedParentReason("g/b", "rev/a", "main"); b.Reason != want {
				t.Errorf("reason = %q, want %q", b.Reason, want)
			}
			if b.Expect.Status != store.TaskPublished || b.Expect.HeadSHA != "hb" || b.Expect.Parents[0].Status != store.TaskLanded {
				t.Errorf("Expect = %+v, want published at hb on landed g/a", b.Expect)
			}
		})
	}
}

func TestDecideRepublishesChildAfterItsParent(t *testing.T) {
	// A three-level stack: g/b's head moved past its published commit, so g/b and then g/c
	// (stacked on g/b's old published commit) are re-published, parent first.
	root := published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha")
	mid := publishedOn(withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb2", "g/a"), "rev/b", "hb1"), true), "ha")
	mid.Parents = map[string]reconcile.ParentForge{"g/a": reconcile.ForgeOpen}
	leaf := publishedOn(withParent(published(task("g/c", store.TaskPublished, "mill/g/b", "hc", "g/b"), "rev/c", "hc"), true), "hb1")
	leaf.Parents = map[string]reconcile.ParentForge{"g/b": reconcile.ForgeOpen}
	got := reconcile.Decide(snap(root, mid, leaf))
	want := [][2]string{{"g/b", "republish"}, {"g/c", "republish"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
	c := find(t, got, "g/c")
	wantExpect := reconcile.Expect{Status: store.TaskPublished, HeadSHA: "hc",
		Parents: []reconcile.ParentExpect{parent("g/b", store.TaskPublished, "hb2", reconcile.ForgeOpen)}}
	if c.Onto != "mill/g/b" || !reflect.DeepEqual(c.Expect, wantExpect) {
		t.Errorf("g/c: Onto %q Expect %+v, want mill/g/b %+v", c.Onto, c.Expect, wantExpect)
	}
}

func TestDecideDoesNotRepublishIntoClosedParentReview(t *testing.T) {
	cases := []struct {
		forge reconcile.ParentForge
		kind  reconcile.Kind
	}{
		{reconcile.ForgeMerged, reconcile.Block},
		{reconcile.ForgeGone, reconcile.Block},
		{reconcile.ForgeUnknown, reconcile.Skip},
	}
	for _, c := range cases {
		t.Run(c.forge.String(), func(t *testing.T) {
			a := published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha")
			b := publishedOn(withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb2", "g/a"), "rev/b", "hb1"), true), "ha")
			b.Parents = map[string]reconcile.ParentForge{"g/a": c.forge}
			got := reconcile.Decide(snap(a, b))
			if k := find(t, got, "g/b"); k.Kind != c.kind || k.Expect.Parents[0].Forge != c.forge {
				t.Fatalf("g/b = %+v, want %s decided on forge %s", k, c.kind, c.forge)
			}
		})
	}
}

func TestDecideWaitsForParentRestackedInSamePass(t *testing.T) {
	s := snap(
		withBase(task("g/a", store.TaskVerified, "main", "ha"), false, []string{"x.go"}),
		withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), true))
	got := reconcile.Decide(s)
	want := [][2]string{{"g/a", "restack"}, {"g/b", "wait-parent"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
}

func TestDecideOrdersLandsBeforeOtherActionsAcrossGoals(t *testing.T) {
	s := snap(withBase(task("g/a", store.TaskVerified, "main", "ha"), false, []string{"x.go"}))
	h := merged(published(task("h/a", store.TaskPublished, "main", "hha"), "rev/ha", "hha"))
	s.Tasks[h.ID] = h
	s.Goals = append(s.Goals, reconcile.Goal{ID: "h", Order: []string{"h/a"}})
	got := reconcile.Decide(s)
	want := [][2]string{{"h/a", "land"}, {"g/a", "restack"}}
	if !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide = %v, want %v", kinds(got), want)
	}
}

func TestDecideIsDeterministic(t *testing.T) {
	s := snap(
		merged(published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha")),
		withParent(task("g/b", store.TaskVerified, "mill/g/a", "hb", "g/a"), false),
		withParent(task("g/c", store.TaskVerified, "mill/g/b", "hc", "g/b"), false))
	first := reconcile.Decide(s)
	for i := 0; i < 20; i++ {
		if got := reconcile.Decide(s); !reflect.DeepEqual(got, first) {
			t.Fatalf("run %d: Decide = %+v, want %+v", i, got, first)
		}
	}
}

func withBase(t reconcile.Task, in bool, conflicts []string) reconcile.Task {
	t.BaseInHead, t.Conflicts = in, conflicts
	return t
}

func withParent(t reconcile.Task, in bool) reconcile.Task {
	t.ParentInHead = in
	return t
}

func publishedOn(t reconcile.Task, sha string) reconcile.Task {
	t.PublishedOn = sha
	return t
}

func TestDecideFlakyGateHeldTask(t *testing.T) {
	t.Parallel()
	held := func(tk reconcile.Task) reconcile.Task {
		tk.RestackBlockedFrom, tk.Branch.FlakySHA = store.TaskVerified, tk.Branch.HeadSHA
		return tk
	}
	other := held(task("a", store.TaskBlocked, "main", "ha"))
	other.Branch.FlakySHA = "older"
	landed := published(held(merged(task("a", store.TaskBlocked, "main", "ha"))), "review/a", "pa")
	par := task("a", store.TaskVerified, "main", "ha")
	child := held(task("b", store.TaskBlocked, "mill/a", "hb", "a"))
	for _, c := range []struct {
		name string
		s    reconcile.Snapshot
		id   string
		want reconcile.Kind
	}{
		{"on its base", snap(withBase(held(task("a", store.TaskBlocked, "main", "ha")), true, nil)), "a", reconcile.Skip},
		{"base moved", snap(withBase(held(task("a", store.TaskBlocked, "main", "ha")), false, nil)), "a", reconcile.Restack},
		{"another head was flaky", snap(withBase(other, true, nil)), "a", reconcile.Gate},
		{"on its parent", snap(withBase(par, true, nil), withParent(child, true)), "b", reconcile.Skip},
		{"parent moved", snap(withBase(par, true, nil), withParent(child, false)), "b", reconcile.Restack},
		{"merged", snap(landed), "a", reconcile.Land},
	} {
		if a := find(t, reconcile.Decide(c.s), c.id); a.Kind != c.want {
			t.Errorf("%s: %s (%s), want %s", c.name, a.Kind, a.Reason, c.want)
		}
	}
}
