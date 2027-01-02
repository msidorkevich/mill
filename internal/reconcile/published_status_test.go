package reconcile_test

import (
	"context"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// sypAs is st, or status when st is published.
func sypAs(st, status string) string {
	if st == store.TaskPublished {
		return status
	}
	return st
}

// sypSnap is s with every published status, also the one a restack blocked, replaced by status.
func sypSnap(s reconcile.Snapshot, status string) reconcile.Snapshot {
	tasks := map[string]reconcile.Task{}
	for id, t := range s.Tasks {
		t.Status, t.RestackBlockedFrom = sypAs(t.Status, status), sypAs(t.RestackBlockedFrom, status)
		tasks[id] = t
	}
	s.Tasks = tasks
	return s
}

// sypActions is as, decided on published tasks, with the statuses it expects replaced by status.
func sypActions(as []reconcile.Action, status string) []reconcile.Action {
	var out []reconcile.Action
	for _, a := range as {
		a.Expect.Status = sypAs(a.Expect.Status, status)
		var ps []reconcile.ParentExpect
		for _, p := range a.Expect.Parents {
			p.Status = sypAs(p.Status, status)
			ps = append(ps, p)
		}
		a.Expect.Parents = ps
		out = append(out, a)
	}
	return out
}

func TestDecideTreatsCIGreenAndCIRedAsPublishedStatus(t *testing.T) {
	t.Parallel()
	const pub = store.TaskPublished
	root := func() reconcile.Task { return published(task("g/a", pub, "main", "ha"), "rev/a", "ha") }
	child := func(head string) reconcile.Task {
		return publishedOn(withParent(published(task("g/b", pub, "mill/g/a", head, "g/a"), "rev/b", "hb"), true), "ha")
	}
	onForge := func(tk reconcile.Task, f reconcile.ParentForge) reconcile.Task {
		tk.Parents = map[string]reconcile.ParentForge{"g/a": f}
		return tk
	}
	blocked := func(tk reconcile.Task) reconcile.Task {
		tk.Status, tk.RestackBlockedFrom = store.TaskBlocked, pub
		return tk
	}
	intoParent := func(tk reconcile.Task) reconcile.Task {
		tk.ReviewMergedInto = map[string]string{"g/a": "rev/a"}
		return tk
	}
	landed := published(task("g/a", store.TaskLanded, "main", "ha"), "rev/a", "ha")
	for _, c := range []struct {
		name string
		s    reconcile.Snapshot
		want [][2]string
	}{
		{"merged", snap(merged(root())), [][2]string{{"g/a", "land"}}},
		{"parent lands", snap(merged(root()), child("hb")), [][2]string{{"g/a", "land"}, {"g/b", "restack"}}},
		{"clean", snap(root(), child("hb")), nil},
		{"conflicts with the base", snap(withBase(root(), false, []string{"x.go"})), [][2]string{{"g/a", "restack"}}},
		{"behind its parent", snap(root(), withParent(child("hb"), false)), [][2]string{{"g/b", "restack"}}},
		{"head moved", snap(root(), onForge(child("hb2"), reconcile.ForgeOpen)), [][2]string{{"g/b", "republish"}}},
		{"parent published again", snap(root(), onForge(publishedOn(child("hb"), "old"), reconcile.ForgeOpen)), [][2]string{{"g/b", "republish"}}},
		{"parent review gone", snap(root(), onForge(child("hb2"), reconcile.ForgeGone)), [][2]string{{"g/b", "block"}}},
		{"parent review unknown", snap(root(), child("hb2")), [][2]string{{"g/b", "skip"}}},
		{"review merged into landed parent", snap(landed, intoParent(child("hb"))), [][2]string{{"g/b", "block"}}},
		{"restack-blocked, review merged into landed parent", snap(landed, blocked(intoParent(child("hb")))), [][2]string{{"g/b", "block"}}},
		{"restack-blocked behind the base", snap(blocked(root())), [][2]string{{"g/a", "restack"}}},
		{"restack-blocked at the base tip", snap(withBase(blocked(root()), true, nil)), [][2]string{{"g/a", "gate"}}},
		{"restack-blocked on its parent", snap(root(), blocked(child("hb"))), [][2]string{{"g/b", "gate"}}},
	} {
		base := reconcile.Decide(c.s)
		if got := kinds(base); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: published: Decide = %v, want %v", c.name, got, c.want)
		}
		for _, st := range []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
			if got, want := reconcile.Decide(sypSnap(c.s, st)), sypActions(base, st); !reflect.DeepEqual(got, want) {
				t.Errorf("%s: %s: Decide =\n%+v\nwant\n%+v", c.name, st, got, want)
			}
		}
	}
}

func TestRecheckProceedsWhenPublishedStatusGotCIResult(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			f := newStack(t)
			a := republishB(t, f)
			if v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.b.TaskID, st) }); v != reconcile.Proceed {
				t.Fatalf("verdict = %+v, want Proceed", v)
			}
			v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.b.TaskID, store.TaskBlocked) })
			wantStale(t, v, "status changed from published to blocked")
		})
	}
}

func TestRecheckProceedsWhenParentPublishedStatusGotCIResult(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			f := newStack(t)
			f.publishBoth(t)
			// Decided without a known forge state, so only the statuses and heads are compared.
			a := reconcile.Action{TaskID: f.b.TaskID, Kind: reconcile.Restack, Expect: reconcile.Expect{
				Status: store.TaskPublished, HeadSHA: f.b.HeadSHA,
				Parents: []reconcile.ParentExpect{parent(f.a.TaskID, store.TaskPublished, f.a.HeadSHA, reconcile.ForgeUnknown)}}}
			if v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.a.TaskID, st) }); v != reconcile.Proceed {
				t.Fatalf("verdict = %+v, want Proceed", v)
			}
		})
	}
}

func TestPassLandsParentAndRestacksChildOfCIGreenAndCIRed(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			f, r := mergedParent(t)
			storetest.SetStatus(t, f.d.Store, f.a.TaskID, st)
			storetest.SetStatus(t, f.d.Store, f.b.TaskID, st)
			if _, err := reconcile.Run(context.Background(), f.d, r); err != nil {
				t.Fatal(err)
			}
			if want := []string{"land " + f.a.TaskID, "restack " + f.b.TaskID}; !reflect.DeepEqual(r.calls, want) {
				t.Fatalf("executed %v, want %v", r.calls, want)
			}
		})
	}
}

func TestRecheckProceedsWhenCIGreenTaskBecameMergeable(t *testing.T) {
	t.Parallel()
	f := newStack(t)
	a := republishB(t, f)
	storetest.SetStatus(t, f.d.Store, f.b.TaskID, store.TaskCIGreen)
	a.Expect.Status = store.TaskCIGreen
	v := recheck(t, f, a, func() { storetest.SetStatus(t, f.d.Store, f.b.TaskID, store.TaskMergeable) })
	if v != reconcile.Proceed {
		t.Fatalf("verdict = %+v, want Proceed", v)
	}
}

func TestPassLandsMergedTaskWithoutGoalInEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			f := newStack(t)
			if err := f.d.Store.CreateTask(ctx, taskspec.Spec{ID: "loose", Title: "Loose", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Size: "S"}); err != nil {
				t.Fatal(err)
			}
			// Its published commit is merged into the remote base.
			base := git(t, f.root, "rev-parse", "HEAD")
			head := commit(t, f.root, "loose.txt")
			git(t, f.root, "push", "-q", "origin", "main")
			git(t, f.root, "fetch", "-q", "origin")
			br := store.Branch{TaskID: "loose", Name: "mill/t/loose", Base: "main", BaseSHA: base, StartSHA: base,
				HeadSHA: head, GateSHA: head, PublishedRef: "review/loose", PublishedSHA: head}
			if err := f.d.Store.SaveBranch(ctx, br); err != nil {
				t.Fatal(err)
			}
			storetest.SetStatus(t, f.d.Store, "loose", st)
			r := &recorder{t: t, st: f.d.Store}
			if _, err := reconcile.Run(ctx, f.d, r); err != nil {
				t.Fatal(err)
			}
			if want := []string{"land loose"}; !reflect.DeepEqual(r.calls, want) {
				t.Fatalf("executed %v, want %v", r.calls, want)
			}
		})
	}
}
