package reconcile_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// reconcileTmpl is the repository newStack starts from: work repository root on main with one
// commit, pushed to and fetched from the bare remote.git that is its origin.
var reconcileTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("r\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "README"},
		{"commit", "-q", "-m", "init"},
		{"init", "-q", "--bare", bare},
		{"remote", "add", "origin", bare},
		{"push", "-q", "origin", "main"},
		{"fetch", "-q", "origin"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

// stack is a repo with a bare remote and goal whose verified task b is stacked on verified
// task a, with Deps reading it on an injected clock, a counting fetch and a counting sleep that
// does not wait.
type stack struct {
	d        reconcile.Deps
	root     string
	bare     string
	a, b     store.Branch
	now      time.Time
	fetches  int
	sleeps   int
	fetchErr error
}

func newStack(t *testing.T) *stack {
	t.Helper()
	ctx := context.Background()
	repos := reconcileTmpl.Copy(t)
	root := filepath.Join(t.TempDir(), "root") // unresolved, as t.TempDir returns it
	if err := os.Rename(filepath.Join(repos, "root"), root); err != nil {
		t.Fatal(err)
	}
	base := git(t, root, "rev-parse", "HEAD")
	bare := filepath.Join(repos, "remote.git")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "stack", Tasks: []taskspec.Spec{
		{ID: "a", Title: "Task a", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "b", Title: "Task b", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}},
	}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "stack", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	aWT, bWT := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/a", aWT, base)
	aHead := commit(t, aWT, "a.txt")
	git(t, root, "worktree", "add", "-q", "-b", "mill/"+g.ID+"/b", bWT, aHead)
	bHead := commit(t, bWT, "b.txt")
	a := store.Branch{TaskID: g.ID + "/a", Name: "mill/" + g.ID + "/a", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: aHead, GateSHA: aHead, Worktree: aWT}
	b := store.Branch{TaskID: g.ID + "/b", Name: "mill/" + g.ID + "/b", Base: a.Name, BaseSHA: aHead, StartSHA: aHead, HeadSHA: bHead, GateSHA: bHead, Worktree: bWT}
	for _, br := range []store.Branch{a, b} {
		if err := s.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AppendEvent(ctx, "task-verdict", "", br.TaskID, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, br.TaskID, store.TaskVerified)
	}
	cfg := config.Default()
	cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	cfg.CheckCmd = "true"
	f := &stack{root: root, bare: bare, a: a, b: b, now: time.Unix(1_000_000, 0)}
	f.d = reconcile.Deps{Store: s, Cfg: cfg, Paths: paths, DetectMerge: ancestorDetect(s, root),
		Now: func() time.Time { return f.now }, Fetched: &reconcile.Fetched{},
		Fetch: func(ctx context.Context, dir, remote string) error {
			f.fetches++
			if f.fetchErr != nil {
				return f.fetchErr
			}
			return gitx.Fetch(ctx, dir, remote)
		},
		Sleep: func(ctx context.Context, d time.Duration) error {
			f.sleeps++
			return nil
		}}
	return f
}

func commit(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "work on "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

// ancestorDetect is a merge detection: a task merged when its published commit is in the
// fetched base branch.
func ancestorDetect(s *store.Store, root string) func(ctx context.Context, id string) (string, string, error) {
	return func(ctx context.Context, id string) (string, string, error) {
		br, err := s.GetBranch(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return "", "", nil
		}
		if err != nil || br.PublishedSHA == "" {
			return "", "", err
		}
		in, err := gitx.IsAncestor(ctx, root, br.PublishedSHA, "refs/remotes/origin/main")
		if err != nil || !in {
			return "", "", err
		}
		c, err := gitx.ContainingCommit(ctx, root, "refs/remotes/origin/main", br.PublishedSHA)
		return "ancestor", c, err
	}
}

// publishBoth publishes a, then b stacked on it, and fetches the review branches.
func (f *stack) publishBoth(t *testing.T) {
	t.Helper()
	for _, id := range []string{f.a.TaskID, f.b.TaskID} {
		if _, err := publish.Publish(context.Background(), publish.Options{Store: f.d.Store, Cfg: f.d.Cfg, Paths: f.d.Paths, TaskID: id}); err != nil {
			t.Fatalf("publish %s: %v", id, err)
		}
	}
	git(t, f.root, "fetch", "-q", "origin")
}

// branch is the stored branch of id.
func (f *stack) branch(t *testing.T, id string) store.Branch {
	t.Helper()
	br, err := f.d.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// moveHead commits on id's worktree and records the new head (and gate) in the store.
func (f *stack) moveHead(t *testing.T, id, file string) string {
	t.Helper()
	br := f.branch(t, id)
	head := commit(t, br.Worktree, file)
	br.HeadSHA, br.GateSHA = head, head
	if err := f.d.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	return head
}

// mergeReview fast-forwards the remote main to id's published commit, as a merge of its pull
// request does, and returns that commit.
func (f *stack) mergeReview(t *testing.T, id string) string {
	t.Helper()
	sha := f.branch(t, id).PublishedSHA
	git(t, f.bare, "update-ref", "refs/heads/main", sha)
	return sha
}

func (f *stack) read(t *testing.T) reconcile.Snapshot {
	t.Helper()
	s, err := reconcile.Read(context.Background(), f.d)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReadStackedChildBehindItsParentDecidesRestack(t *testing.T) {
	f := newStack(t)
	aHead := f.moveHead(t, f.a.TaskID, "a2.txt")
	s := f.read(t)
	if !s.Tasks[f.a.TaskID].BaseInHead || s.Tasks[f.b.TaskID].ParentInHead {
		t.Fatalf("snapshot: a BaseInHead %v, b ParentInHead %v; want true, false", s.Tasks[f.a.TaskID].BaseInHead, s.Tasks[f.b.TaskID].ParentInHead)
	}
	got := reconcile.Decide(s)
	want := []reconcile.Action{{
		TaskID: f.b.TaskID, Kind: reconcile.Restack, Onto: f.a.Name, OntoSHA: aHead,
		Reason: "does not hold the head of its parent " + f.a.TaskID,
		Expect: reconcile.Expect{Status: store.TaskVerified, HeadSHA: f.b.HeadSHA,
			Parents: []reconcile.ParentExpect{{ID: f.a.TaskID, Status: store.TaskVerified, HeadSHA: aHead, Forge: reconcile.ForgeUnknown}}},
	}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Decide(Read) =\n%+v\nwant\n%+v", got, want)
	}
}

func TestReadParentMergedLandsItAndRestacksChildOntoBase(t *testing.T) {
	f := newStack(t)
	f.publishBoth(t)
	aPub := f.mergeReview(t, f.a.TaskID)
	git(t, f.root, "fetch", "-q", "origin")
	s := f.read(t)
	if s.BaseTip != aPub {
		t.Fatalf("BaseTip = %s, want a's published commit %s", s.BaseTip, aPub)
	}
	b := s.Tasks[f.b.TaskID]
	if b.PublishedOn != aPub || b.Parents[f.a.TaskID] != reconcile.ForgeMerged || b.Merge.Method != "" {
		t.Fatalf("b = %+v, want published on %s, parent merged, b unmerged", b, aPub)
	}
	got := reconcile.Decide(s)
	if want := [][2]string{{f.a.TaskID, "land"}, {f.b.TaskID, "restack"}}; !reflect.DeepEqual(kinds(got), want) {
		t.Fatalf("Decide(Read) = %v, want %v", kinds(got), want)
	}
	r := got[1]
	if r.Onto != "main" || r.OntoSHA != aPub || !r.Landed {
		t.Errorf("restack of b: Onto %q OntoSHA %q Landed %v, want main %s true", r.Onto, r.OntoSHA, r.Landed, aPub)
	}
	if want := []reconcile.ParentExpect{{ID: f.a.TaskID, Status: store.TaskLanded, HeadSHA: f.a.HeadSHA, Forge: reconcile.ForgeMerged}}; !reflect.DeepEqual(r.Expect.Parents, want) {
		t.Errorf("Expect.Parents = %+v, want %+v", r.Expect.Parents, want)
	}
}

func TestReadSelectsOnlyTheGivenTasks(t *testing.T) {
	f := newStack(t)
	f.d.Tasks = []string{f.b.TaskID}
	s := f.read(t)
	if len(s.Goals) != 1 || !reflect.DeepEqual(s.Goals[0].Order, []string{f.b.TaskID}) {
		t.Fatalf("Goals = %+v, want only %s in the order", s.Goals, f.b.TaskID)
	}
	if _, ok := s.Tasks[f.a.TaskID]; !ok {
		t.Errorf("Tasks lack the dependency %s of a selected task", f.a.TaskID)
	}
}
