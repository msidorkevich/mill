package keeper

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// lcpChildren are the three tasks stacked on the parent g1/a.
var lcpChildren = []string{"g1/c1", "g1/c2", "g1/c3"}

// lcpSetup is a published parent g1/a with three published children stacked on it (each
// with a commit of its own), and a forge clone of the remote that plays the review host.
// on_update is set once everything is published, so that every later re-publish runs it.
func lcpSetup(t *testing.T) (*ksmEnv, map[string]string) {
	t.Helper()
	var more []taskspec.Spec
	for _, id := range lcpChildren {
		_, l := store.SplitTaskID(id)
		more = append(more, taskspec.Spec{ID: l, Title: "Task " + l, Kind: "implement", Spec: "add " + l,
			Acceptance: []string{l + " exists"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}})
	}
	e := setupWith(t, "true", runner.Script{}, more...)
	e.o.Claimer = store.NewClaimer("keep")
	e.o.GateSlotPoll = pipelinedRestackPoll
	e.o.Cfg.CleanOnLand = "off"
	ctx := context.Background()
	wts := map[string]string{}
	for _, id := range lcpChildren {
		_, l := store.SplitTaskID(id)
		wt := filepath.Join(t.TempDir(), l)
		name := "mill/" + id
		git(t, e.root, "worktree", "add", "-q", "-b", name, wt, e.head)
		head := writeCommit(t, wt, l+".txt", l+"\n", "work on "+l)
		if err := e.o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "mill/" + taskID, BaseSHA: e.head,
			StartSHA: e.head, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.o.Store.AppendEvent(ctx, "task-verdict", "g1", id, map[string]any{"attempt": 1, "head": head,
			"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, e.o.Store, id, store.TaskVerified)
		wts[id] = wt
	}
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", e.bare, forge)
	ke := &ksmEnv{env: e, forge: forge}
	ke.ksmPublish(t, taskID)
	for _, id := range lcpChildren {
		ke.ksmPublish(t, id)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	return ke, wts
}

// lcpHost lands the parent's children once the first child's gate starts after its restack,
// as a merge check of the same pass does: by then the pass has read its child list and
// restacked every child, so the children land between their restack and their gate and
// re-publish (the g72 order).
type lcpHost struct {
	host.Host
	wts    map[string]bool
	land   func() error
	once   sync.Once
	err    error
	landed atomic.Bool
}

func (h *lcpHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	if h.wts[spec.Dir] {
		h.once.Do(func() {
			h.err = h.land()
			h.landed.Store(true)
		})
	}
	return h.Host.Start(ctx, spec)
}

// lcpLandChildren waits until every child was restacked, merges each child's review on the
// forge and lands it under the pass's claimer.
func lcpLandChildren(t *testing.T, e *ksmEnv) error {
	ctx := context.Background()
	for _, id := range lcpChildren {
		if !pipelinedRestackWaitEvent(t, ctx, e.o.Store, id, "task-restacked") {
			return fmt.Errorf("%s was never restacked", id)
		}
	}
	for _, id := range lcpChildren {
		if err := ldpLand(ctx, e.o.Store, e.o.Claimer, id); err != nil {
			return fmt.Errorf("land %s: %w", id, err)
		}
	}
	return nil
}

// lcpEvents counts the events of kind recorded for task id after seq.
func lcpEvents(t *testing.T, s *store.Store, id, kind string, after int64) int {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == kind && int64(ev.Seq) > after {
			n++
		}
	}
	return n
}

// A pass in which the parent and then all of its children merge lands all four: a child that
// landed after the pass read it is neither gated, re-published nor pushed, and the pass goes on.
func TestKeepPassSkipsLandedChildrenOfLandedParent(t *testing.T) {
	t.Parallel()
	e, wts := lcpSetup(t)
	ctx := context.Background()
	// The parent's review merges, and main moves on, so the children are restacked onto it.
	e.ksmMerge(t, publish.ReviewRef(taskID), "main")
	git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
	writeCommit(t, e.forge, "other.txt", "main moves on\n", "main moves on")
	git(t, e.forge, "push", "-q", "origin", "main")
	pushes := e.ksmPushLog(t)
	h := &lcpHost{Host: e.o.Host, wts: map[string]bool{}, land: func() error { return lcpLandChildren(t, e) }}
	for _, wt := range wts {
		h.wts[wt] = true
	}
	e.o.Host = h
	hooksBefore := map[string]int{}
	for _, id := range lcpChildren {
		hooksBefore[id] = lcpEvents(t, e.o.Store, id, hook.RunEvent, 0)
	}

	res, err := Pass(ctx, e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if !h.landed.Load() || h.err != nil {
		t.Fatalf("children landed during the pass = %v (%v)\n%s", h.landed.Load(), h.err, e.out)
	}
	for _, id := range append([]string{taskID}, lcpChildren...) {
		if tk := mergeRecheckStatus(t, e.o.Store, id); tk.Status != store.TaskLanded {
			t.Errorf("%s is %s (%s), want landed\n%s", id, tk.Status, tk.Reason, e.out)
		}
	}
	log := ksmRead(t, pushes)
	for _, id := range lcpChildren {
		landedAt := pipelinedRestackSeq(e.o.Store, id, "task-landed")
		if n := lcpEvents(t, e.o.Store, id, "task-restacked", landedAt); n != 0 {
			t.Errorf("%s restacked %d times after it landed\n%s", id, n, e.out)
		}
		if n := lcpEvents(t, e.o.Store, id, hook.RunEvent, 0); n != hooksBefore[id] {
			t.Errorf("%s: %d hook runs during the pass, want none\n%s", id, n-hooksBefore[id], e.out)
		}
		if strings.Contains(log, "refs/heads/"+publish.ReviewRef(id)) {
			t.Errorf("pushed to the review branch of %s:\n%s", id, log)
		}
		if !strings.Contains(e.out.String(), id+": landed during the pass; skipped") {
			t.Errorf("no skip line for %s:\n%s", id, e.out)
		}
	}
	for _, r := range append(res.Sync.Republished, res.Republished...) {
		t.Errorf("re-published %s onto %s", r.TaskID, r.Ref)
	}
	for _, b := range res.Sync.Blocked {
		t.Errorf("sync blocked %s: %s", b.TaskID, b.Reason)
	}
	for _, b := range res.Blocked {
		t.Errorf("blocked %s: %s", b.TaskID, b.Reason)
	}
}
