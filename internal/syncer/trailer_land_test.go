package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// trailerLandEnv is a fixture whose tasks are published as review/<id>, with clean_on_land
// "all" and this repository's id.
type trailerLandEnv struct {
	o      Options
	bare   string
	repoID string
	out    *bytes.Buffer
	br     map[string]store.Branch
}

// trailerLandSetup builds the fixture: one goal g1 with a task g1/<id> per id. before, when
// set, runs on the local main first (to put commits in the base history under the tasks).
// Each task has one commit off main whose message carries its Mill-Task and this repository's
// Mill-Repo, published as review/g1/<id>.
func trailerLandSetup(t *testing.T, before func(e *trailerLandEnv), ids ...string) *trailerLandEnv {
	t.Helper()
	ctx := context.Background()
	o, bare := fixture(t)
	o.Cfg.CleanOnLand = "all"
	e := &trailerLandEnv{o: o, bare: bare, out: &bytes.Buffer{}, br: map[string]store.Branch{}}
	e.o.Out = e.out
	id, err := o.Store.RepoID(ctx, o.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	e.repoID = id
	pl := plan.Plan{Goal: "trailer"}
	for _, short := range ids {
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: short, Title: "Task " + short, Kind: "implement", Spec: "write",
			Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"})
	}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := o.Store.CreateGoal(ctx, "trailer", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(e)
		git(t, o.Paths.Root, "push", "-q", "origin", "main")
	}
	base := git(t, o.Paths.Root, "rev-parse", "main")
	for _, short := range ids {
		tid := g.ID + "/" + short
		wt := filepath.Join(t.TempDir(), tid)
		name := "mill/" + tid
		git(t, o.Paths.Root, "worktree", "add", "-q", "-b", name, wt, base)
		head := writeCommit(t, wt, short+".txt", "work on "+tid+"\n\nMill-Task: "+tid+"\nMill-Repo: "+e.repoID)
		git(t, o.Paths.Root, "push", "-q", "origin", name+":refs/heads/review/"+tid)
		br := store.Branch{TaskID: tid, Name: name, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head,
			Worktree: wt, PublishedSHA: head, PublishedRef: "review/" + tid}
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, o.Store, tid, store.TaskPublished)
		e.br[tid] = br
	}
	return e
}

// trailerLandForge clones the remote on main, lets change move main and pushes it; it returns
// main's new tip.
func trailerLandForge(t *testing.T, e *trailerLandEnv, change func(dir string)) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", e.bare, f)
	git(t, f, "checkout", "-q", "-B", "main", "origin/main")
	change(f)
	git(t, f, "push", "-q", "origin", "main")
	return git(t, f, "rev-parse", "HEAD")
}

func trailerLandSync(t *testing.T, e *trailerLandEnv) Result {
	t.Helper()
	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// trailerLandKept checks that the worktree, the local branch and the remote review branch of
// task id all still exist.
func trailerLandKept(t *testing.T, e *trailerLandEnv, id string) {
	t.Helper()
	br := e.br[id]
	if _, err := os.Stat(br.Worktree); err != nil {
		t.Errorf("%s: worktree %s is gone: %v", id, br.Worktree, err)
	}
	if !gitx.BranchExists(context.Background(), e.o.Paths.Root, br.Name) {
		t.Errorf("%s: local branch %s is gone", id, br.Name)
	}
	if out := git(t, e.bare, "branch", "--list", br.PublishedRef); out == "" {
		t.Errorf("%s: remote branch %s is gone", id, br.PublishedRef)
	}
}

// trailerLandGone checks that the worktree, the local branch and the remote review branch of
// task id were all removed.
func trailerLandGone(t *testing.T, e *trailerLandEnv, id string) {
	t.Helper()
	br := e.br[id]
	if _, err := os.Stat(br.Worktree); !os.IsNotExist(err) {
		t.Errorf("%s: worktree %s still exists: %v", id, br.Worktree, err)
	}
	if gitx.BranchExists(context.Background(), e.o.Paths.Root, br.Name) {
		t.Errorf("%s: local branch %s still exists", id, br.Name)
	}
	if out := git(t, e.bare, "branch", "--list", br.PublishedRef); out != "" {
		t.Errorf("%s: remote branch %s still exists", id, br.PublishedRef)
	}
}

func trailerLandStatus(t *testing.T, e *trailerLandEnv, id string) string {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// trailerLandCheckTrailerLanding checks that res lands t by trailer in commit and keeps its
// branches, with the note in the result, the log and the event.
func trailerLandCheckTrailerLanding(t *testing.T, e *trailerLandEnv, res Result, commit string) {
	t.Helper()
	note := "landed by trailer only; branches kept, remove them with `mill clean g1/t` after checking"
	if TrailerNote("g1/t") != note {
		t.Errorf("note = %q, want %q", TrailerNote("g1/t"), note)
	}
	if len(res.Landed) != 1 || res.Landed[0] != (Landed{TaskID: "g1/t", Method: MethodTrailer, Commit: commit, Note: note}) {
		t.Fatalf("landed = %+v, want t by trailer in %s", res.Landed, commit)
	}
	if st := trailerLandStatus(t, e, "g1/t"); st != store.TaskLanded {
		t.Errorf("status = %s, want landed", st)
	}
	if len(res.Cleaned) != 0 {
		t.Errorf("cleaned = %+v, want nothing", res.Cleaned)
	}
	if len(res.NotCleaned) != 1 || res.NotCleaned[0] != (NotCleaned{TaskID: "g1/t", Reason: note}) {
		t.Errorf("not cleaned = %+v, want t with the note", res.NotCleaned)
	}
	if line := "g1/t: landed in " + short(commit) + " (trailer): " + note; !strings.Contains(e.out.String(), line) {
		t.Errorf("log missing %q:\n%s", line, e.out.String())
	}
	ev := lbLandedEvents(t, e.o, "g1/t")
	if len(ev) != 1 || ev[0]["method"] != MethodTrailer || ev[0]["commit"] != commit || ev[0]["note"] != note {
		t.Errorf("task-landed events = %v", ev)
	}
	trailerLandKept(t, e, "g1/t")
}

func TestSyncDoesNotLandOnUnrelatedTrailerInBaseHistory(t *testing.T) {
	t.Parallel()
	// An unrelated commit naming task t is already in the base history under the published
	// commit (another goal reused the id).
	e := trailerLandSetup(t, func(e *trailerLandEnv) {
		writeCommit(t, e.o.Paths.Root, "old.txt", "unrelated old work\n\nMill-Task: g1/t")
	}, "t")
	res := trailerLandSync(t, e)
	if len(res.Landed) != 0 || trailerLandStatus(t, e, "g1/t") != store.TaskPublished {
		t.Fatalf("landed = %+v, status %s; want t still published", res.Landed, trailerLandStatus(t, e, "g1/t"))
	}
	trailerLandKept(t, e, "g1/t")

	// A commit after the published one names t, but from another repository.
	trailerLandForge(t, e, func(f string) {
		writeCommit(t, f, "other.txt", "work elsewhere\n\nMill-Task: g1/t\nMill-Repo: 0000beef")
	})
	res = trailerLandSync(t, e)
	if len(res.Landed) != 0 || trailerLandStatus(t, e, "g1/t") != store.TaskPublished {
		t.Fatalf("landed = %+v, status %s; want t still published", res.Landed, trailerLandStatus(t, e, "g1/t"))
	}
	trailerLandKept(t, e, "g1/t")
}

func TestSyncTrailerLandingWithThisRepoIDKeepsBranches(t *testing.T) {
	t.Parallel()
	e := trailerLandSetup(t, nil, "t")
	commit := trailerLandForge(t, e, func(f string) {
		writeCommit(t, f, "t-redone.txt", "t, redone on the forge\n\nMill-Task: g1/t\nMill-Repo: "+e.repoID)
	})
	res := trailerLandSync(t, e)
	trailerLandCheckTrailerLanding(t, e, res, commit)

	// A later sync still keeps them and says so again.
	e.out.Reset()
	res = trailerLandSync(t, e)
	if len(res.Cleaned) != 0 || len(res.NotCleaned) != 1 || res.NotCleaned[0].Reason != TrailerNote("g1/t") {
		t.Errorf("second sync: cleaned = %+v, not cleaned = %+v", res.Cleaned, res.NotCleaned)
	}
	trailerLandKept(t, e, "g1/t")
}

func TestSyncLandsSquashMergeOfOwnCommitByTrailer(t *testing.T) {
	t.Parallel()
	e := trailerLandSetup(t, nil, "t")
	commit := trailerLandForge(t, e, func(f string) {
		git(t, f, "fetch", "-q", "origin")
		msg := git(t, f, "log", "-1", "--format=%B", "origin/review/g1/t")
		git(t, f, "merge", "-q", "--squash", "origin/review/g1/t")
		if err := os.WriteFile(filepath.Join(f, "t.txt"), []byte("t, edited on merge\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, f, "add", "t.txt")
		git(t, f, "commit", "-q", "-m", msg)
	})
	res := trailerLandSync(t, e)
	trailerLandCheckTrailerLanding(t, e, res, commit)
}

func TestSyncAncestorAndPatchLandingsStillCleanUp(t *testing.T) {
	t.Parallel()
	e := trailerLandSetup(t, nil, "a", "p")
	trailerLandForge(t, e, func(f string) {
		git(t, f, "fetch", "-q", "origin")
		git(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g1/a", "origin/review/g1/a")
		git(t, f, "cherry-pick", "origin/review/g1/p")
	})
	res := trailerLandSync(t, e)
	methods := map[string]string{}
	for _, l := range res.Landed {
		methods[l.TaskID] = l.Method
		if l.Note != "" {
			t.Errorf("%s landed with note %q", l.TaskID, l.Note)
		}
	}
	if methods["g1/a"] != MethodAncestor || methods["g1/p"] != MethodPatch || len(methods) != 2 {
		t.Fatalf("landed = %+v, want a by ancestor and p by patch", res.Landed)
	}
	if len(res.Cleaned) != 2 || len(res.NotCleaned) != 0 {
		t.Errorf("cleaned = %+v, not cleaned = %+v", res.Cleaned, res.NotCleaned)
	}
	trailerLandGone(t, e, "g1/a")
	trailerLandGone(t, e, "g1/p")
}
