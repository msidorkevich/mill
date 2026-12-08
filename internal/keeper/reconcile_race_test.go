package keeper

import (
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// raceEnv is a goal of three verified tasks stacked a <- c <- d in a temporary repo with a
// bare remote and a forge clone of it that plays the review host. The keeper runs with a clock
// that moves a second on every read and millisecond fetch, gate slot and load intervals, so
// that every re-check fetches the remote again and nothing waits.
type raceEnv struct {
	*env
	forge string
	ids   map[string]string // local id -> task id
	mu    sync.Mutex
	// beforeAct runs once, at the first re-check of the pass's reconcile: the keeper's fetch
	// before a re-check is its seam between a decision and its action.
	beforeAct func()
	acted     bool
}

func raceRepo(t *testing.T) *raceEnv {
	t.Helper()
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write " + id, Acceptance: []string{id + " exists"},
			Owns: []string{}, Size: "S", DependsOn: deps}
	}
	e := &raceEnv{env: setupWith(t, "true", runner.Script{}, spec("c", "a"), spec("d", "c")),
		ids: map[string]string{"a": taskID, "c": "g1/c", "d": "g1/d"}}
	ctx := context.Background()
	prevName, prevSHA := "mill/"+taskID, e.head
	for _, l := range []string{"c", "d"} {
		id := e.ids[l]
		wt := filepath.Join(t.TempDir(), l)
		name := "mill/" + id
		git(t, e.root, "worktree", "add", "-q", "-b", name, wt, prevSHA)
		head := writeCommit(t, wt, l+".txt", l+"\n", "work on "+l)
		if err := e.o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: prevName, BaseSHA: prevSHA,
			StartSHA: prevSHA, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.o.Store.AppendEvent(ctx, "task-verdict", "g1", id, map[string]any{"attempt": 1, "head": head,
			"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, e.o.Store, id, store.TaskVerified)
		prevName, prevSHA = name, head
	}
	e.o.Now = raceClock()
	e.o.MergeRecheckInterval = time.Millisecond
	e.o.GateSlotPoll = time.Millisecond
	e.o.LoadPoll = time.Millisecond
	e.o.Cfg.CleanOnLand = "off"
	e.o.Claimer = store.NewClaimer("keep")
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		e.mu.Lock()
		fn := e.beforeAct
		if e.acted {
			fn = nil
		}
		e.acted = true
		e.mu.Unlock()
		if fn != nil {
			fn()
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	e.forge = filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", e.bare, e.forge)
	return e
}

// raceClock is a clock that starts at the epoch and moves a second on every read.
func raceClock() func() time.Time {
	var mu sync.Mutex
	now := time.Unix(0, 0)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

// raceOnce has the next pass run fn between its first decision that is re-checked and the
// action, and reports whether it ran.
func (e *raceEnv) raceOnce(fn func()) func() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	ran := false
	e.acted = false
	e.beforeAct = func() { ran = true; fn() }
	return func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return ran
	}
}

// racePublish publishes local task l.
func (e *raceEnv) racePublish(t *testing.T, l string) {
	t.Helper()
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: e.ids[l]}); err != nil {
		t.Fatalf("publish %s: %v", l, err)
	}
}

// raceMerge merges the review branch of local task l into main on the remote with a merge
// commit, as the review host does when a review is merged.
func (e *raceEnv) raceMerge(t *testing.T, l string) {
	t.Helper()
	src := publish.ReviewRef(e.ids[l])
	git(t, e.forge, "fetch", "-q", "--prune", "origin")
	git(t, e.forge, "checkout", "-q", "-B", "main", "origin/main")
	git(t, e.forge, "merge", "-q", "--no-ff", "-m", "Merge "+src, "origin/"+src)
	git(t, e.forge, "push", "-q", "origin", "main")
}

// racePushLog installs a hook on the remote that records every ref update it receives and
// returns the log's path.
func (e *raceEnv) racePushLog(t *testing.T) string {
	t.Helper()
	log := filepath.Join(t.TempDir(), "pushes.log")
	testenv.WriteExecutable(t, filepath.Join(e.bare, "hooks", "pre-receive"), []byte("#!/bin/sh\ncat >> '"+log+"'\n"))
	return log
}

// raceNewWork gives local task l a new commit to re-publish.
func (e *raceEnv) raceNewWork(t *testing.T, l string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, l+"2.txt", "more\n", "more work on "+l)
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

// racePass runs one keeper pass and fails the test on an error.
func (e *raceEnv) racePass(t *testing.T) Result {
	t.Helper()
	e.out.Reset()
	res, err := Pass(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	return res
}

// raceRemoteRef is the commit of the review branch of local task l on the remote ("main" for
// the base branch), "" when it has none.
func (e *raceEnv) raceRemoteRef(t *testing.T, l string) string {
	t.Helper()
	name := "main"
	if l != "main" {
		name = publish.ReviewRef(e.ids[l])
	}
	return git(t, e.bare, "for-each-ref", "--format=%(objectname)", "refs/heads/"+name)
}

func (e *raceEnv) raceStatus(t *testing.T, l string) string {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// raceEvents counts the events of local task l by kind.
func (e *raceEnv) raceEvents(t *testing.T, l string) map[string]int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, ev := range evs {
		n[ev.Kind]++
	}
	return n
}

// raceUntouched checks that landed task l got no restack, gate or publish event since before
// and that its review branch on the remote is still at ref.
func (e *raceEnv) raceUntouched(t *testing.T, l string, before map[string]int, ref string) {
	t.Helper()
	after := e.raceEvents(t, l)
	for _, k := range []string{"task-restacked", "task-gate", "task-published"} {
		if after[k] != before[k] {
			t.Errorf("%s events of %s: %d, want %d\n%s", k, l, after[k], before[k], e.out)
		}
	}
	if got := e.raceRemoteRef(t, l); got != ref {
		t.Errorf("the review branch of %s on the remote moved from %s to %s: a push reached the review branch of a landed task", l, ref, got)
	}
}

func raceLanded(res Result, id string) bool {
	for _, l := range res.Sync.Landed {
		if l.TaskID == id {
			return true
		}
	}
	return false
}

func raceRebased(res Result, id string) bool {
	for _, r := range res.Rebased {
		if r.TaskID == id {
			return true
		}
	}
	for _, r := range res.Sync.Restacked {
		if r.TaskID == id {
			return true
		}
	}
	return false
}

func raceRepublished(res Result, id string) bool {
	for _, r := range append(res.Republished, res.Sync.Republished...) {
		if r.TaskID == id {
			return true
		}
	}
	return false
}

func raceSkipped(res Result, id string) string {
	for _, s := range res.Skipped {
		if s.TaskID == id {
			return s.Reason
		}
	}
	return ""
}

func TestReconcileRaceKeepLandsParentAndChildrenMergedBeforePass(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	for _, l := range []string{"a", "c", "d"} {
		e.racePublish(t, l)
	}
	refs, events := map[string]string{}, map[string]map[string]int{}
	for _, l := range []string{"a", "c", "d"} {
		e.raceMerge(t, l)
		refs[l] = e.raceRemoteRef(t, l)
		events[l] = e.raceEvents(t, l)
	}
	pushes := e.racePushLog(t)

	res := e.racePass(t)
	for _, l := range []string{"a", "c", "d"} {
		if st := e.raceStatus(t, l); st != store.TaskLanded {
			t.Errorf("%s is %s, want landed\n%s", l, st, e.out)
		}
		if !raceLanded(res, e.ids[l]) {
			t.Errorf("landed = %+v, want %s", res.Sync.Landed, e.ids[l])
		}
		if n := e.raceEvents(t, l)["task-landed"]; n != 1 {
			t.Errorf("task-landed events of %s = %d, want 1", l, n)
		}
		if raceRebased(res, e.ids[l]) || raceRepublished(res, e.ids[l]) {
			t.Errorf("%s was restacked or re-published: %+v", l, res)
		}
		e.raceUntouched(t, l, events[l], refs[l])
	}
	if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 || len(res.Skipped) != 0 || len(res.Sync.GateRed) != 0 {
		t.Errorf("blocked = %+v %+v, skipped = %+v, gate red = %+v", res.Blocked, res.Sync.Blocked, res.Skipped, res.Sync.GateRed)
	}
	if got := ksmRead(t, pushes); got != "" {
		t.Errorf("the pass pushed to the remote:\n%s", got)
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Errorf("agent runs = %d, want none", n)
	}
}

func TestReconcileRaceKeepLandsChildMergedBeforeParent(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	a, c := e.ids["a"], e.ids["c"]
	e.racePublish(t, "a")
	e.racePublish(t, "c")
	// The child's review is merged into main first; it is stacked on the parent's review, so
	// it brings the parent's published commit along.
	e.raceMerge(t, "c")
	aRef, cRef := e.raceRemoteRef(t, "a"), e.raceRemoteRef(t, "c")
	aBefore, cBefore := e.raceEvents(t, "a"), e.raceEvents(t, "c")

	res := e.racePass(t)
	if st := e.raceStatus(t, "c"); st != store.TaskLanded {
		t.Fatalf("child is %s, want landed\n%s", st, e.out)
	}
	if !raceLanded(res, c) || raceRebased(res, c) || raceRepublished(res, c) {
		t.Errorf("want %s landed only: %+v", c, res)
	}
	// The parent's published commit is in main through the child's merge: it lands too.
	if st := e.raceStatus(t, "a"); st != store.TaskLanded || !raceLanded(res, a) {
		t.Errorf("parent is %s (landed = %+v), want landed", st, res.Sync.Landed)
	}
	for _, l := range []string{"a", "c"} {
		if n := e.raceEvents(t, l)["task-landed"]; n != 1 {
			t.Errorf("task-landed events of %s = %d, want 1", l, n)
		}
	}
	e.raceUntouched(t, "c", cBefore, cRef)
	e.raceUntouched(t, "a", aBefore, aRef)
	if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 {
		t.Errorf("blocked = %+v %+v", res.Blocked, res.Sync.Blocked)
	}
}

func TestReconcileRaceKeepSkipsTaskMergedBetweenDecisionAndAction(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	c := e.ids["c"]
	e.racePublish(t, "a")
	e.racePublish(t, "c")
	e.raceNewWork(t, "c")
	// The child's re-publish is the pass's first re-checked action.
	ran := e.raceOnce(func() { e.raceMerge(t, "c") })
	cRef := e.raceRemoteRef(t, "c")
	before := e.raceEvents(t, "c")

	res := e.racePass(t)
	if !ran() {
		t.Fatalf("the pass re-checked no action\n%s", e.out)
	}
	if reason := raceSkipped(res, c); !strings.Contains(reason, "merged into main") {
		t.Errorf("skipped = %+v, want %s skipped as merged since the snapshot\n%s", res.Skipped, c, e.out)
	}
	if raceRepublished(res, c) || raceRebased(res, c) {
		t.Errorf("%s was re-published or restacked: %+v", c, res)
	}
	e.raceUntouched(t, "c", before, cRef)

	res = e.racePass(t)
	if st := e.raceStatus(t, "c"); st != store.TaskLanded {
		t.Fatalf("child is %s after the next pass, want landed\n%s", st, e.out)
	}
	if st := e.raceStatus(t, "a"); st != store.TaskLanded {
		t.Errorf("parent is %s, want landed with the child's merge", st)
	}
	if n := e.raceEvents(t, "c")["task-landed"]; n != 1 {
		t.Errorf("task-landed events of the child = %d, want 1", n)
	}
	e.raceUntouched(t, "c", before, cRef)
}

func TestReconcileRaceKeepPushesChildOntoBaseWhenParentMergedBeforeRepublish(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	a, c := e.ids["a"], e.ids["c"]
	e.racePublish(t, "a")
	e.racePublish(t, "c")
	e.raceNewWork(t, "c")
	// The child's re-publish is the pass's first re-checked action.
	ran := e.raceOnce(func() { e.raceMerge(t, "a") })
	cBefore := e.raceRemoteRef(t, "c")

	res := e.racePass(t)
	if !ran() {
		t.Fatalf("the pass re-checked no action\n%s", e.out)
	}
	aRef := e.raceRemoteRef(t, "a")
	if reason := raceSkipped(res, c); !strings.Contains(reason, publish.ReviewRef(a)) || !strings.Contains(reason, "merged") {
		t.Errorf("skipped = %+v, want %s skipped as its parent's review merged since the snapshot\n%s", res.Skipped, c, e.out)
	}
	if got := e.raceRemoteRef(t, "c"); got != cBefore {
		t.Errorf("the review branch of %s moved from %s to %s: pushed onto the merged review of %s", c, cBefore, got, a)
	}
	aEvents := e.raceEvents(t, "a")

	// The next pass moves the child onto main (the parent landed by then).
	res = e.racePass(t)
	if st := e.raceStatus(t, "a"); st != store.TaskLanded {
		t.Fatalf("parent is %s, want landed\n%s", st, e.out)
	}
	if st := e.raceStatus(t, "c"); st != store.TaskPublished {
		t.Fatalf("child is %s, want published\n%s", st, e.out)
	}
	if !raceRepublished(res, c) {
		t.Errorf("republished = %+v %+v, want %s\n%s", res.Republished, res.Sync.Republished, c, e.out)
	}
	if n := e.raceEvents(t, "c")["task-restacked"]; n != 1 {
		t.Errorf("task-restacked events of the child = %d, want 1", n)
	}
	main := e.raceRemoteRef(t, "main")
	cRef := e.raceRemoteRef(t, "c")
	if cRef == cBefore {
		t.Fatalf("the review branch of %s was not re-published\n%s", c, e.out)
	}
	if got := git(t, e.bare, "rev-parse", cRef+"^"); got != main {
		t.Errorf("the review of %s sits on %s, want the remote main %s", c, got, main)
	}
	if br, _ := e.o.Store.GetBranch(context.Background(), c); br.Base != "main" || br.PublishedSHA != cRef {
		t.Errorf("child branch = %+v, want base main published at %s", br, cRef)
	}
	if n := e.raceEvents(t, "a")["task-landed"]; n != 1 {
		t.Errorf("task-landed events of the parent = %d, want 1", n)
	}
	e.raceUntouched(t, "a", aEvents, aRef)
}
