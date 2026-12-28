package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// rfnFanIn is setupFanIn with both of c's dependencies landed on main and main moved on past
// them (with setup's task of goal g1), c recorded as based on the new tip while its head still holds the merge of a onto
// b's head (the old base), c published from its net change on the new tip and ci-green, and
// a fake status hook that appends a line per ready event to records.
type rfnFanIn struct {
	*fanIn
	records string
	tip     string
}

func rfnSetup(t *testing.T) *rfnFanIn {
	t.Helper()
	f := setupFanIn(t, "true", runner.Script{})
	ctx := context.Background()
	s := f.o.Store
	git(t, f.root, "merge", "-q", "--no-ff", "-m", "land b", f.bBranch)
	git(t, f.root, "merge", "-q", "--no-ff", "-m", "land a", f.aBranch)
	tip := writeCommit(t, f.root, "other.txt", "other\n", "main moves other.txt")
	git(t, f.root, "push", "-q", "origin", "main")
	storetest.SetStatus(t, s, "g2/a", store.TaskLanded)
	storetest.SetStatus(t, s, "g2/b", store.TaskLanded)
	// setup's own task of goal g1 is landed too, so no combined check holds c back.
	storetest.SetStatus(t, s, taskID, store.TaskLanded)

	if err := s.SaveBranch(ctx, store.Branch{TaskID: fanInID, Name: "mill/g2/c", Base: "main", BaseSHA: tip,
		StartSHA: f.cStart, HeadSHA: f.cHead, GateSHA: f.cHead, Worktree: f.cWT}); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: f.o.Cfg, Paths: f.o.Paths, Host: f.o.Host, TaskID: fanInID}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, fanInID, store.TaskCIGreen)

	r := &rfnFanIn{fanIn: f, records: filepath.Join(t.TempDir(), "ready"), tip: tip}
	f.o.Cfg.HookTimeout = config.Duration{Duration: commandTimeout}
	f.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"ready"'*) echo ready >> '` + r.records + `'; exit 0;; *) exit 64;; esac`
	f.o.Claimer = store.NewClaimer("keep")
	return r
}

// rfnReadyPass runs the ready step of one pass and returns its result.
func (r *rfnFanIn) rfnReadyPass(t *testing.T) []ReadyHook {
	t.Helper()
	k := &keeper{Options: r.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
	if err := k.readyForReview(context.Background()); err != nil {
		t.Fatalf("readyForReview: %v\n%s", err, r.out)
	}
	return k.res.ReadyHooks
}

func (r *rfnFanIn) rfnSent(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(r.records)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(b)))
}

// rfnMarkedReady returns the heads of the marked-ready events of id.
func rfnMarkedReady(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, ev := range evs {
		if ev.Kind != MarkedReadyEvent {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		heads = append(heads, d.Head)
	}
	return heads
}

func TestReadyMarksFanInWhoseNetChangeIsPublished(t *testing.T) {
	t.Parallel()
	r := rfnSetup(t)
	before := mustBranch(t, r.o.Store, fanInID)
	if treeOf(t, r.root, before.PublishedSHA) == treeOf(t, r.root, before.HeadSHA) {
		t.Fatal("fixture: the published tree equals the head's tree")
	}
	if got := git(t, r.root, "rev-parse", before.PublishedSHA+"^"); got != r.tip {
		t.Fatalf("fixture: published commit is on %s, want the base tip %s", got, r.tip)
	}

	hooks := r.rfnReadyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != fanInID || hooks[0].HeadSHA != before.PublishedSHA {
		t.Fatalf("hooks = %+v, want one successful ready event for %s at %s\n%s", hooks, fanInID, before.PublishedSHA, r.out)
	}
	if n := r.rfnSent(t); n != 1 {
		t.Fatalf("status hook got %d ready events, want 1\n%s", n, r.out)
	}
	if heads := rfnMarkedReady(t, r.o.Store, fanInID); len(heads) != 1 || heads[0] != before.PublishedSHA {
		t.Fatalf("marked-ready heads = %v, want [%s]", heads, before.PublishedSHA)
	}
	if got := mustBranch(t, r.o.Store, fanInID).PublishedSHA; got != before.PublishedSHA {
		t.Fatalf("published commit moved to %s, want it left at %s\n%s", got, before.PublishedSHA, r.out)
	}

	// A second pass sends nothing again for the same published commit.
	if hooks := r.rfnReadyPass(t); len(hooks) != 0 || r.rfnSent(t) != 1 {
		t.Fatalf("second pass: hooks = %+v, %d sent; want nothing sent again\n%s", hooks, r.rfnSent(t), r.out)
	}
	for _, bad := range []string{fanInID + ": published tree differs from head", "re-publishing"} {
		if strings.Contains(r.out.String(), bad) {
			t.Fatalf("output contains %q:\n%s", bad, r.out)
		}
	}
}

func TestReadyDoesNotMarkFanInWhenUpToDateCheckCannotReadTheBase(t *testing.T) {
	t.Parallel()
	r := rfnSetup(t)
	ctx := context.Background()
	br := mustBranch(t, r.o.Store, fanInID)
	// A recorded base that is no commit leaves the net change unknown: not up to date.
	br.StartSHA, br.BaseSHA = "", strings.Repeat("1", 40)
	if err := r.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}

	if hooks := r.rfnReadyPass(t); len(hooks) != 0 || r.rfnSent(t) != 0 {
		t.Fatalf("hooks = %+v, %d sent; want no ready event when the check cannot decide\n%s", hooks, r.rfnSent(t), r.out)
	}
	if heads := rfnMarkedReady(t, r.o.Store, fanInID); len(heads) != 0 {
		t.Fatalf("marked-ready heads = %v, want none", heads)
	}
	if !strings.Contains(r.out.String(), fanInID+": not marked ready for review at") ||
		!strings.Contains(r.out.String(), "whether the published commit is up to date is unknown") {
		t.Fatalf("the undecided check is not logged as a skip:\n%s", r.out)
	}
}
