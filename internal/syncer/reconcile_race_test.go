package syncer

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
)

// raceEnv is the stack p <- c <- d of smSetup (a temporary repo with a bare remote and a forge
// clone), run with a clock that moves a second on every read and millisecond fetch and gate
// slot intervals, so that every re-check fetches the remote again and nothing waits.
type raceEnv struct {
	*smEnv
	mu        sync.Mutex
	beforeAct func(reconcile.Action) // run between each decision and its re-check
}

func raceRepo(t *testing.T) *raceEnv {
	t.Helper()
	e := &raceEnv{smEnv: smSetup(t)}
	e.o.Now = raceClock()
	e.o.MergeRecheckInterval = time.Millisecond
	e.o.GateSlotPoll = time.Millisecond
	e.o.Cfg.CheckCmd = "true"
	e.o.BeforeAct = func(a reconcile.Action) {
		e.mu.Lock()
		fn := e.beforeAct
		e.mu.Unlock()
		if fn != nil {
			fn(a)
		}
	}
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

// raceOnce runs fn the first time the pass is about to act on task id with an action of kind.
func (e *raceEnv) raceOnce(id string, kind reconcile.Kind, fn func()) *bool {
	ran := new(bool)
	e.mu.Lock()
	defer e.mu.Unlock()
	e.beforeAct = func(a reconcile.Action) {
		if a.TaskID == id && a.Kind == kind && !*ran {
			*ran = true
			fn()
		}
	}
	return ran
}

// racePass runs one sync and fails the test on an error.
func (e *raceEnv) racePass(t *testing.T) Result {
	t.Helper()
	e.out.Reset()
	res, err := Sync(context.Background(), e.o)
	if err != nil {
		t.Fatalf("sync: %v\n%s", err, e.out)
	}
	return res
}

// raceNewWork gives local task l a new commit to re-publish.
func (e *raceEnv) raceNewWork(t *testing.T, l string) {
	t.Helper()
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, e.ids[l])
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, l+"2.txt", "more work on "+l)
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

// raceRemoteRef is the commit of the remote branch name, "" when it has none.
func (e *raceEnv) raceRemoteRef(t *testing.T, name string) string {
	t.Helper()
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
	return e.smEventKinds(t, e.ids[l])
}

func raceLanded(res Result, id string) bool {
	for _, l := range res.Landed {
		if l.TaskID == id {
			return true
		}
	}
	return false
}

func raceRestacked(res Result, id string) bool {
	for _, r := range res.Restacked {
		if r.TaskID == id {
			return true
		}
	}
	return false
}

func raceRepublished(res Result, id string) bool {
	for _, r := range res.Republished {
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
	if got := e.raceRemoteRef(t, "review/"+e.ids[l]); got != ref {
		t.Errorf("review/%s on the remote moved from %s to %s: a push reached the review branch of a landed task", e.ids[l], ref, got)
	}
}

func TestReconcileRaceSyncLandsParentAndChildrenMergedBeforePass(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	for _, l := range []string{"p", "c", "d"} {
		e.smPublish(t, l)
	}
	refs, events := map[string]string{}, map[string]map[string]int{}
	for _, l := range []string{"p", "c", "d"} {
		e.smMerge(t, "review/"+e.ids[l], "main")
		refs[l] = e.raceRemoteRef(t, "review/"+e.ids[l])
		events[l] = e.raceEvents(t, l)
	}
	pushes := e.smPushLog(t)

	res := e.racePass(t)
	for _, l := range []string{"p", "c", "d"} {
		if st := e.raceStatus(t, l); st != store.TaskLanded {
			t.Errorf("%s is %s, want landed\n%s", l, st, e.out)
		}
		if !raceLanded(res, e.ids[l]) {
			t.Errorf("landed = %+v, want %s", res.Landed, e.ids[l])
		}
		if n := e.raceEvents(t, l)["task-landed"]; n != 1 {
			t.Errorf("task-landed events of %s = %d, want 1", l, n)
		}
		e.raceUntouched(t, l, events[l], refs[l])
	}
	if len(res.Restacked) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 || len(res.Skipped) != 0 {
		t.Errorf("restacked = %+v, republished = %+v, blocked = %+v, skipped = %+v", res.Restacked, res.Republished, res.Blocked, res.Skipped)
	}
	if got := smRead(t, pushes); got != "" {
		t.Errorf("the sync pushed to the remote:\n%s", got)
	}
}

func TestReconcileRaceSyncLandsChildMergedBeforeParent(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	p, c := e.ids["p"], e.ids["c"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	// The child's review is merged into main first; it is stacked on the parent's review, so
	// it brings the parent's published commit along.
	e.smMerge(t, "review/"+c, "main")
	pRef, cRef := e.raceRemoteRef(t, "review/"+p), e.raceRemoteRef(t, "review/"+c)
	pBefore, cBefore := e.raceEvents(t, "p"), e.raceEvents(t, "c")

	res := e.racePass(t)
	if st := e.raceStatus(t, "c"); st != store.TaskLanded {
		t.Fatalf("child is %s, want landed\n%s", st, e.out)
	}
	if !raceLanded(res, c) || raceRestacked(res, c) || raceRepublished(res, c) {
		t.Errorf("landed = %+v, restacked = %+v, republished = %+v; want %s landed only", res.Landed, res.Restacked, res.Republished, c)
	}
	// The parent's published commit is in main through the child's merge: it lands too.
	if st := e.raceStatus(t, "p"); st != store.TaskLanded || !raceLanded(res, p) {
		t.Errorf("parent is %s (landed = %+v), want landed", st, res.Landed)
	}
	for _, l := range []string{"p", "c"} {
		if n := e.raceEvents(t, l)["task-landed"]; n != 1 {
			t.Errorf("task-landed events of %s = %d, want 1", l, n)
		}
	}
	e.raceUntouched(t, "c", cBefore, cRef)
	e.raceUntouched(t, "p", pBefore, pRef)
	if len(res.Blocked) != 0 {
		t.Errorf("blocked = %+v", res.Blocked)
	}
}

func TestReconcileRaceSyncSkipsTaskMergedBetweenDecisionAndAction(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	c := e.ids["c"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	e.raceNewWork(t, "c")
	ran := e.raceOnce(c, reconcile.Republish, func() { e.smMerge(t, "review/"+c, "main") })
	cRef := e.raceRemoteRef(t, "review/"+c)
	before := e.raceEvents(t, "c")

	res := e.racePass(t)
	if !*ran {
		t.Fatalf("the pass decided no re-publish of %s\n%s", c, e.out)
	}
	if reason := raceSkipped(res, c); !strings.Contains(reason, "merged into main") {
		t.Errorf("skipped = %+v, want %s skipped as merged since the snapshot\n%s", res.Skipped, c, e.out)
	}
	if st := e.raceStatus(t, "c"); st != store.TaskPublished {
		t.Errorf("child is %s after the first pass, want published", st)
	}
	if raceRepublished(res, c) || raceLanded(res, c) {
		t.Errorf("republished = %+v, landed = %+v; want neither for %s", res.Republished, res.Landed, c)
	}
	e.raceUntouched(t, "c", before, cRef)

	res = e.racePass(t)
	if st := e.raceStatus(t, "c"); st != store.TaskLanded || !raceLanded(res, c) {
		t.Fatalf("child is %s after the next pass (landed = %+v), want landed\n%s", st, res.Landed, e.out)
	}
	if st := e.raceStatus(t, "p"); st != store.TaskLanded {
		t.Errorf("parent is %s, want landed with the child's merge", st)
	}
	if n := e.raceEvents(t, "c")["task-landed"]; n != 1 {
		t.Errorf("task-landed events of the child = %d, want 1", n)
	}
	e.raceUntouched(t, "c", before, cRef)
}

func TestReconcileRaceSyncPushesChildOntoBaseWhenParentMergedBeforeRepublish(t *testing.T) {
	t.Parallel()
	e := raceRepo(t)
	p, c := e.ids["p"], e.ids["c"]
	e.smPublish(t, "p")
	e.smPublish(t, "c")
	e.raceNewWork(t, "c")
	ran := e.raceOnce(c, reconcile.Republish, func() { e.smMerge(t, "review/"+p, "main") })
	cBefore := e.raceRemoteRef(t, "review/"+c)

	res := e.racePass(t)
	if !*ran {
		t.Fatalf("the pass decided no re-publish of %s\n%s", c, e.out)
	}
	pRef := e.raceRemoteRef(t, "review/"+p)
	if reason := raceSkipped(res, c); !strings.Contains(reason, "review/"+p) || !strings.Contains(reason, "merged") {
		t.Errorf("skipped = %+v, want %s skipped as its parent's review merged since the snapshot\n%s", res.Skipped, c, e.out)
	}
	if got := e.raceRemoteRef(t, "review/"+c); got != cBefore {
		t.Errorf("review/%s moved from %s to %s: pushed onto the merged review/%s", c, cBefore, got, p)
	}
	pEvents := e.raceEvents(t, "p")

	// The next pass lands the parent and moves the child onto main.
	res = e.racePass(t)
	if st := e.raceStatus(t, "p"); st != store.TaskLanded {
		t.Fatalf("parent is %s, want landed\n%s", st, e.out)
	}
	if st := e.raceStatus(t, "c"); st != store.TaskPublished {
		t.Fatalf("child is %s, want published\n%s", st, e.out)
	}
	if !raceRepublished(res, c) {
		t.Errorf("republished = %+v, want %s\n%s", res.Republished, c, e.out)
	}
	if n := e.raceEvents(t, "c")["task-restacked"]; n != 1 {
		t.Errorf("task-restacked events of the child = %d, want 1", n)
	}
	main := e.raceRemoteRef(t, "main")
	cRef := e.raceRemoteRef(t, "review/"+c)
	if cRef == cBefore {
		t.Fatalf("review/%s was not re-published\n%s", c, e.out)
	}
	if got := git(t, e.bare, "rev-parse", cRef+"^"); got != main {
		t.Errorf("review/%s sits on %s, want the remote main %s", c, got, main)
	}
	if br, _ := e.o.Store.GetBranch(context.Background(), c); br.Base != "main" || br.PublishedSHA != cRef {
		t.Errorf("child branch = %+v, want base main published at %s", br, cRef)
	}
	if n := e.raceEvents(t, "p")["task-landed"]; n != 1 {
		t.Errorf("task-landed events of the parent = %d, want 1", n)
	}
	e.raceUntouched(t, "p", pEvents, pRef)
}
