package publish

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// rwtWant fails t unless err is a refusal by the dependency rule that carries the wait want,
// shown as text.
func rwtWant(t *testing.T, err error, want store.Wait, text string) {
	t.Helper()
	var re *RefusedError
	if !errors.As(err, &re) || re.Rule != ruleParent {
		t.Fatalf("publish = %v, want a refusal by the dependency rule", err)
	}
	if !re.Wait.Equal(want) {
		t.Errorf("wait = %+v, want %+v (refusal %q)", re.Wait, want, re.Msg)
	}
	if got := re.Wait.Text(); got != text {
		t.Errorf("text = %q, want %q", got, text)
	}
}

// rwtStack is stackedFixture (b on a) with a published, when publish is set, and o for b.
func rwtStack(t *testing.T, publish bool) (o Options, a, b store.Branch) {
	t.Helper()
	o, a, b = stackedFixture(t)
	if publish {
		o.TaskID = a.TaskID
		if _, err := Publish(context.Background(), o); err != nil {
			t.Fatalf("publish a: %v", err)
		}
	}
	o.TaskID = b.TaskID
	return o, a, b
}

// rwtMoveHead records the HEAD of br's worktree as its head.
func rwtMoveHead(t *testing.T, s *store.Store, br store.Branch) {
	t.Helper()
	br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
	if err := s.SetBranchHead(context.Background(), br); err != nil {
		t.Fatal(err)
	}
}

func TestRefusalCarriesWaitOnItsParent(t *testing.T) {
	t.Parallel()
	parent := func(step, id string) store.Wait {
		return store.Wait{Kind: store.WaitParent, For: step, Tasks: []string{id}}
	}
	for _, tc := range []struct {
		name string
		// refused sets the case up and returns the refusal, its wait and the text of the wait.
		refused func(t *testing.T) (error, store.Wait, string)
	}{
		{"unpublished parent", func(t *testing.T) (error, store.Wait, string) {
			o, a, _ := rwtStack(t, false)
			_, err := Publish(context.Background(), o)
			return err, parent(store.WaitForPublish, a.TaskID), "publishes when " + a.TaskID + " is published"
		}},
		{"parent has to land", func(t *testing.T) (error, store.Wait, string) {
			o, a, _ := rwtStack(t, true)
			o.Cfg.PublishStacked = false
			_, err := Publish(context.Background(), o)
			return err, parent(store.WaitForLand, a.TaskID), "publishes when " + a.TaskID + " lands; run `mill sync` after merging it"
		}},
		{"parent has unpublished changes", func(t *testing.T) (error, store.Wait, string) {
			o, a, _ := rwtStack(t, true)
			ldCommit(t, a.Worktree, "more.txt")
			rwtMoveHead(t, o.Store, a)
			_, err := Publish(context.Background(), o)
			return err, parent(store.WaitForPublishChanges, a.TaskID), "publishes when " + a.TaskID + " publishes its new changes"
		}},
		{"branch lacks the parent's head", func(t *testing.T) (error, store.Wait, string) {
			o, a, _ := rwtStack(t, true)
			git(t, a.Worktree, "commit", "-q", "--allow-empty", "-m", "same tree")
			rwtMoveHead(t, o.Store, a)
			_, err := Publish(context.Background(), o)
			return err, parent(store.WaitForRestack, a.TaskID), "publishes after `mill sync` or `mill keep` restacks it onto " + a.TaskID
		}},
		{"branch lacks the head of its empty parent", func(t *testing.T) (error, store.Wait, string) {
			e := newEmptyStack(t)
			e.approve(t, e.b)
			git(t, e.b.Worktree, "commit", "-q", "--allow-empty", "-m", "same tree")
			rwtMoveHead(t, e.o.Store, e.b)
			_, err := e.publish(e.c)
			return err, parent(store.WaitForRestack, e.b.TaskID), "publishes after `mill sync` or `mill keep` restacks it onto " + e.b.TaskID
		}},
		{"parent lacks a landed dependency", func(t *testing.T) (error, store.Wait, string) {
			f := newLandedDepStack(t, true)
			_, err := Publish(context.Background(), f.o)
			p := f.p.TaskID
			w := parent(store.WaitForRestack, p)
			w.Ref = p
			return err, w, "publishes after " + p + " is restacked onto the base branch and published again (`mill sync` or `mill keep` restack it): " + p + " lacks a landed dependency"
		}},
		{"no net change", func(t *testing.T) (error, store.Wait, string) {
			e := newEmptyStack(t)
			_, err := e.publish(e.b)
			w := parent(store.WaitForLand, e.a.TaskID)
			w.Detail = store.WaitDetailNoNetChange
			return err, w, "lands when " + e.a.TaskID + " lands: it has no net change"
		}},
		{"merged parent is busy", func(t *testing.T) (error, store.Wait, string) {
			f := newParentCheck(t, "open")
			f.o.Cfg.Status = ""
			f.mergeParentReview(t)
			f.o.LandParent = func(context.Context, string) (bool, error) { return false, nil }
			_, err := Publish(context.Background(), f.o)
			return err, parent(store.WaitForLand, f.a.TaskID), "publishes when " + f.a.TaskID + " lands; run `mill sync` after merging it"
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err, want, text := tc.refused(t)
			rwtWant(t, err, want, text)
		})
	}
}

func TestRefusalCarriesWaitOnFanInDependencies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _, br := fixture(t)
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	// d is stacked on p, the deepest of its dependencies; x and y have to land first.
	pl := plan.Plan{Goal: "fan-in", Tasks: []taskspec.Spec{spec("r"), spec("p", "r"), spec("x"), spec("y"), spec("d", "x", "y", "p")}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := o.Store.CreateGoal(ctx, "fan-in", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	o.TaskID = g.ID + "/d"
	d := store.Branch{TaskID: o.TaskID, Name: "mill/" + o.TaskID, Base: "main", BaseSHA: br.BaseSHA, StartSHA: br.BaseSHA, Worktree: filepath.Join(t.TempDir(), "d")}
	git(t, o.Paths.Root, "worktree", "add", "-q", "-b", d.Name, d.Worktree, d.BaseSHA)
	d.HeadSHA = ldCommit(t, d.Worktree, "d.txt")
	d.GateSHA = d.HeadSHA
	ldVerified(t, o.Store, d)

	x, y := g.ID+"/x", g.ID+"/y"
	_, err = Publish(ctx, o)
	rwtWant(t, err, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{x, y}},
		"publishes when "+x+", "+y+" land; run `mill sync` after merging them")

	storetest.SetStatus(t, o.Store, x, store.TaskLanded)
	_, err = Publish(ctx, o)
	rwtWant(t, err, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{y}},
		"publishes when "+y+" lands; run `mill sync` after merging it")
}

// A task that only the next sync moves on waits for the move onto the base branch and names no
// task: no publish or landing ends that wait.
func TestRefusalCarriesWaitForTheMoveOntoTheBase(t *testing.T) {
	t.Parallel()
	want := store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"}
	const text = "publishes when `mill sync` moves it onto main"
	t.Run("branch based on its landed parent", func(t *testing.T) {
		t.Parallel()
		o, a, _ := rwtStack(t, false)
		storetest.SetStatus(t, o.Store, a.TaskID, store.TaskLanded)
		_, err := Publish(context.Background(), o)
		rwtWant(t, err, want, text)
	})
	t.Run("review below its empty parent landed", func(t *testing.T) {
		t.Parallel()
		e := newEmptyStack(t)
		e.approve(t, e.b)
		root := e.o.Paths.Root
		git(t, root, "merge", "-q", "--no-ff", "--no-edit", e.aPub.SHA)
		git(t, root, "push", "-q", "origin", "main")
		e.o.LandParent = func(_ context.Context, id string) (bool, error) {
			storetest.SetStatus(t, e.o.Store, id, store.TaskLanded)
			return true, nil
		}
		_, err := e.publish(e.c)
		rwtWant(t, err, want, text)
	})
}
