package publish

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// emptyStack is a goal stacked a <- b <- c: a is published, b (verified, not approved) has no
// net change against a, and c (verified) has one commit on b.
type emptyStack struct {
	o       Options
	a, b, c store.Branch
	aPub    Result
}

func newEmptyStack(t *testing.T) *emptyStack {
	t.Helper()
	o, _, _ := fixture(t)
	o.Cfg.PublishStacked = true // children publish stacked on their parent's review
	ctx := context.Background()
	root := o.Paths.Root
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "empty stack", Tasks: []taskspec.Spec{spec("a"), spec("b", "a"), spec("c", "b")}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := o.Store.CreateGoal(ctx, "empty stack", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	prev := store.Branch{Name: "main", HeadSHA: git(t, root, "rev-parse", "HEAD")}
	branch := func(l string) store.Branch {
		br := store.Branch{TaskID: g.ID + "/" + l, Name: "mill/" + g.ID + "/" + l, Base: prev.Name, BaseSHA: prev.HeadSHA, StartSHA: prev.HeadSHA, Worktree: filepath.Join(t.TempDir(), l)}
		git(t, root, "worktree", "add", "-q", "-b", br.Name, br.Worktree, prev.HeadSHA)
		br.HeadSHA = ldCommit(t, br.Worktree, l+".txt")
		if l == "b" {
			git(t, br.Worktree, "rm", "-q", "b.txt")
			git(t, br.Worktree, "commit", "-q", "-m", "undo b")
			br.HeadSHA = git(t, br.Worktree, "rev-parse", "HEAD")
		}
		br.GateSHA = br.HeadSHA
		ldVerified(t, o.Store, br)
		prev = br
		return br
	}
	e := &emptyStack{o: o}
	e.a, e.b, e.c = branch("a"), branch("b"), branch("c")
	if e.aPub, err = e.publish(e.a); err != nil {
		t.Fatalf("publish a: %v", err)
	}
	return e
}

func (e *emptyStack) publish(br store.Branch) (Result, error) {
	o := e.o
	o.TaskID = br.TaskID
	return Publish(context.Background(), o)
}

func (e *emptyStack) approve(t *testing.T, br store.Branch) {
	t.Helper()
	if err := e.o.Store.ApproveTask(context.Background(), br.TaskID, 0); err != nil {
		t.Fatal(err)
	}
}

func (e *emptyStack) status(t *testing.T, br store.Branch) string {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), br.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

func TestEmptyStackTaskWaitsForItsPublishedParent(t *testing.T) {
	t.Parallel()
	e := newEmptyStack(t)
	e.approve(t, e.b)
	_, err := e.publish(e.b)
	parent, ok := ParentRefusal(err)
	if !ok || parent != e.a.TaskID || RestackRefusal(err) {
		t.Fatalf("publish of the empty b = %v, want a refusal naming %s", err, e.a.TaskID)
	}
	if _, ok := RestackParentRefusal(err); ok {
		t.Errorf("%v asks to restack the parent", err)
	}
	want := e.b.TaskID + " has no net change against review/" + e.a.TaskID + "; it lands when " + e.a.TaskID + " lands"
	if !strings.Contains(err.Error(), want) {
		t.Errorf("error = %q, want %q in it", err, want)
	}
	if st := e.status(t, e.b); st != store.TaskVerified {
		t.Errorf("b is %s, want verified", st)
	}
}

func TestEmptyStackTaskLandsOnceItsParentLanded(t *testing.T) {
	t.Parallel()
	e := newEmptyStack(t)
	storetest.SetStatus(t, e.o.Store, e.a.TaskID, store.TaskLanded)
	e.b.Base = "main"
	if err := e.o.Store.SaveBranch(context.Background(), e.b); err != nil {
		t.Fatal(err)
	}
	res, err := e.publish(e.b)
	if err != nil || !res.Empty {
		t.Fatalf("publish b = %+v, %v; want an empty landing", res, err)
	}
	if st := e.status(t, e.b); st != store.TaskLanded {
		t.Errorf("b is %s, want landed", st)
	}
}

func TestEmptyStackChildIsPublishedOnTheReviewBelowItsEmptyParent(t *testing.T) {
	t.Parallel()
	e := newEmptyStack(t)
	e.approve(t, e.b)
	res, err := e.publish(e.c)
	if err != nil {
		t.Fatal(err)
	}
	if res.Parent != e.aPub.SHA || res.Onto != ReviewRef(e.a.TaskID) {
		t.Errorf("c was published on %s at %s, want %s at %s", res.Onto, res.Parent, ReviewRef(e.a.TaskID), e.aPub.SHA)
	}
	if got := git(t, e.o.Paths.Root, "diff", "--name-only", res.Parent, res.SHA); got != "c.txt" {
		t.Errorf("c's published commit changes %q, want c.txt", got)
	}
}

func TestEmptyStackChildOfUnapprovedOrChangedParentIsRefused(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"not approved", "not empty", "ancestor not published"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newEmptyStack(t)
			if name != "not approved" {
				e.approve(t, e.b)
			}
			moved := e.b
			if name == "ancestor not published" {
				moved = e.a
			}
			if name != "not approved" {
				moved.HeadSHA = ldCommit(t, moved.Worktree, "more.txt")
				if err := e.o.Store.SetBranchHead(context.Background(), moved); err != nil {
					t.Fatal(err)
				}
			}
			_, err := e.publish(e.c)
			parent, ok := ParentRefusal(err)
			if !ok || parent != e.b.TaskID || !strings.Contains(err.Error(), "which is verified; publish it first") {
				t.Errorf("publish c = %v, want a refusal until %s is published", err, e.b.TaskID)
			}
		})
	}
}

func TestEmptyStackChildWithoutTheEmptyParentsHeadNeedsARestack(t *testing.T) {
	t.Parallel()
	e := newEmptyStack(t)
	e.approve(t, e.b)
	ldCommit(t, e.b.Worktree, "more.txt")
	git(t, e.b.Worktree, "revert", "--no-edit", "HEAD")
	e.b.HeadSHA = git(t, e.b.Worktree, "rev-parse", "HEAD")
	if err := e.o.Store.SetBranchHead(context.Background(), e.b); err != nil {
		t.Fatal(err)
	}
	if _, err := e.publish(e.c); !RestackRefusal(err) {
		t.Errorf("publish c = %v, want a refusal that asks for a restack", err)
	}
}

func TestEmptyStackChildWaitsWhenTheReviewBelowWasMerged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := newEmptyStack(t)
	e.approve(t, e.b)
	root := e.o.Paths.Root
	git(t, root, "merge", "-q", "--no-ff", "--no-edit", e.aPub.SHA)
	git(t, root, "push", "-q", "origin", "main")
	landed := ""
	e.o.LandParent = func(_ context.Context, id string) (bool, error) {
		landed = id
		storetest.SetStatus(t, e.o.Store, id, store.TaskLanded)
		return true, nil
	}
	_, err := e.publish(e.c)
	var re *RefusedError
	if !errors.As(err, &re) || re.Parent != e.b.TaskID || landed != e.a.TaskID {
		t.Fatalf("publish c = %v (landed %q), want a refusal naming %s", err, landed, e.b.TaskID)
	}
	br, err := e.o.Store.GetBranch(ctx, e.c.TaskID)
	if err != nil || br.PublishedSHA != "" {
		t.Errorf("c was published at %q (%v)", br.PublishedSHA, err)
	}
}
