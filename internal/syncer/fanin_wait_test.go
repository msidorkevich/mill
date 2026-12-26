package syncer

import (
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

// fanInWait is a goal with verified tasks a and b off main and fan-in c on both: c's branch is
// b's head with a merged in and its own commit on top. a changes f.txt.
type fanInWait struct {
	o     Options
	bare  string
	goal  string
	base  string // the main commit a and b start from
	wt    func(l string) string
	name  func(l string) string
	saveB func(l, baseSHA, start, head string)
}

// fanInWaitCommit writes content to file in dir and commits it, returning the new head.
func fanInWaitCommit(t *testing.T, dir, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", file)
	git(t, dir, "commit", "-q", "-m", "write "+file)
	return git(t, dir, "rev-parse", "HEAD")
}

// fanInWaitGoal builds the goal; cOwn, when set, is what c's own commit writes to f.txt.
func fanInWaitGoal(t *testing.T, cOwn string) fanInWait {
	t.Helper()
	return fanInWaitGoalPlan(t, cOwn, false)
}

// fanInWaitGoalPlan is fanInWaitGoal; with z set, a also depends on a task z that has no
// branch yet, which makes a the deepest parent of c.
func fanInWaitGoalPlan(t *testing.T, cOwn string, z bool) fanInWait {
	t.Helper()
	ctx := context.Background()
	o, bare := fixture(t)
	s, root := o.Store, o.Paths.Root
	base := fanInWaitCommit(t, root, "f.txt", "x")
	git(t, root, "push", "-q", "origin", "main")
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "fan", Tasks: []taskspec.Spec{spec("a"), spec("b"), spec("c", "a", "b")}}
	if z {
		pl.Tasks = []taskspec.Spec{spec("z"), spec("a", "z"), spec("b"), spec("c", "a", "b")}
	}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "fan", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := fanInWait{o: o, bare: bare, goal: g.ID, base: base,
		wt:   func(l string) string { return filepath.Join(dir, l) },
		name: func(l string) string { return "mill/" + g.ID + "/" + l }}
	f.saveB = func(l, baseSHA, start, head string) {
		t.Helper()
		baseName := "main"
		if l == "c" {
			baseName = f.name("b")
		}
		if err := s.SaveBranch(ctx, store.Branch{TaskID: f.id(l), Name: f.name(l), Base: baseName, BaseSHA: baseSHA, StartSHA: start,
			HeadSHA: head, GateSHA: head, Worktree: f.wt(l)}); err != nil {
			t.Fatal(err)
		}
	}
	git(t, root, "worktree", "add", "-q", "-b", f.name("a"), f.wt("a"), base)
	f.saveB("a", base, base, fanInWaitCommit(t, f.wt("a"), "f.txt", "a"))
	git(t, root, "worktree", "add", "-q", "-b", f.name("b"), f.wt("b"), base)
	bHead := fanInWaitCommit(t, f.wt("b"), "b.txt", "b")
	f.saveB("b", base, base, bHead)
	git(t, root, "worktree", "add", "-q", "-b", f.name("c"), f.wt("c"), bHead)
	git(t, f.wt("c"), "-c", "user.name=t", "-c", "user.email=t@t", "merge", "-q", "--no-ff", "-m", "merge a", f.name("a"))
	start := git(t, f.wt("c"), "rev-parse", "HEAD")
	cHead := fanInWaitCommit(t, f.wt("c"), "c.txt", "c")
	if cOwn != "" {
		cHead = fanInWaitCommit(t, f.wt("c"), "f.txt", cOwn)
	}
	f.saveB("c", bHead, start, cHead)
	for _, l := range []string{"a", "b", "c"} {
		storetest.SetStatus(t, s, f.id(l), store.TaskVerified)
	}
	return f
}

func (f fanInWait) id(l string) string { return store.TaskID(f.goal, l) }

// moveMain commits f.txt = "m" on main, pushes it and moves b onto it by hand. It returns the
// new main commit.
func (f fanInWait) moveMain(t *testing.T) string {
	t.Helper()
	root := f.o.Paths.Root
	main := fanInWaitCommit(t, root, "f.txt", "m")
	git(t, root, "push", "-q", "origin", "main")
	git(t, f.wt("b"), "reset", "-q", "--hard", main)
	f.saveB("b", main, main, fanInWaitCommit(t, f.wt("b"), "b.txt", "b"))
	return main
}

// rebuildA puts a's branch on onto with one commit writing content to f.txt.
func (f fanInWait) rebuildA(t *testing.T, onto, content string) string {
	t.Helper()
	git(t, f.wt("a"), "reset", "-q", "--hard", onto)
	head := fanInWaitCommit(t, f.wt("a"), "f.txt", content)
	f.saveB("a", onto, onto, head)
	return head
}

func TestFanInRestackWaitWhileParentUnmovedThenRestacksOnceItMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := fanInWaitGoal(t, "")
	s := f.o.Store
	main := f.moveMain(t)
	cOld, err := s.GetBranch(ctx, f.id("c"))
	if err != nil {
		t.Fatal(err)
	}
	// a is being worked on, so this sync cannot move it onto the new main: merging it into c,
	// now on b's new head, conflicts in f.txt.
	other := store.NewClaimer("run")
	if err := s.ClaimTasks(ctx, other, []string{f.id("a")}); err != nil {
		t.Fatal(err)
	}
	res, err := Sync(ctx, f.o)
	if err != nil {
		t.Fatal(err)
	}
	c := f.id("c")
	if len(res.Waiting) != 1 || res.Waiting[0].TaskID != c {
		t.Fatalf("waiting = %+v, want %s (blocked %+v)", res.Waiting, c, res.Blocked)
	}
	for _, b := range res.Blocked {
		if b.TaskID == c {
			t.Errorf("%s is blocked: %s", c, b.Reason)
		}
	}
	want := "waiting to restack: parent " + f.id("a") + " has not moved onto its new base yet (conflict at merging " + f.id("a") + " in f.txt)"
	if res.Waiting[0].Reason != want {
		t.Errorf("reason = %q, want %q", res.Waiting[0].Reason, want)
	}
	tk, err := s.GetTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified || tk.RestackWait != want {
		t.Errorf("%s = %s with wait %q, want verified waiting with %q", c, tk.Status, tk.RestackWait, want)
	}
	if br, _ := s.GetBranch(ctx, c); br.HeadSHA != cOld.HeadSHA || br.BaseSHA != cOld.BaseSHA {
		t.Errorf("branch of %s changed: %+v, was %+v", c, br, cOld)
	}
	if head := git(t, f.wt("c"), "rev-parse", "HEAD"); head != cOld.HeadSHA {
		t.Errorf("worktree of %s at %s, want its old head %s", c, head, cOld.HeadSHA)
	}

	// a moves onto the new main, resolving the conflict there: the next sync restacks c.
	if err := s.ReleaseClaims(ctx, other, []string{f.id("a")}); err != nil {
		t.Fatal(err)
	}
	aHead := f.rebuildA(t, main, "a")
	res, err = Sync(ctx, f.o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Waiting) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("waiting = %+v, blocked = %+v; want c restacked", res.Waiting, res.Blocked)
	}
	restacked := false
	for _, r := range res.Restacked {
		restacked = restacked || r.TaskID == c
	}
	if !restacked {
		t.Errorf("restacked = %+v, want %s", res.Restacked, c)
	}
	tk, err = s.GetTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if tk.RestackWait != "" || tk.Status == store.TaskBlocked {
		t.Errorf("%s = %s with wait %q, want the wait cleared", c, tk.Status, tk.RestackWait)
	}
	br, err := s.GetBranch(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if in, err := gitx.IsAncestor(ctx, f.o.Paths.Root, aHead, br.HeadSHA); err != nil || !in {
		t.Errorf("%s does not contain a's new head %s: %+v (%v)", c, aHead, br, err)
	}
}

func TestFanInRestackWaitBlocksAConflictOnTheParentsCurrentHeads(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// c's own commit rewrites a's f.txt; a's new commit on the same main conflicts with it.
	f := fanInWaitGoal(t, "c")
	s := f.o.Store
	c := f.id("c")
	git(t, f.wt("a"), "reset", "-q", "--hard", f.name("a"))
	f.saveB("a", f.base, f.base, fanInWaitCommit(t, f.wt("a"), "f.txt", "a2"))
	// An earlier wait does not survive the block.
	if err := s.SetRestackWait(ctx, c, "waiting to restack: earlier"); err != nil {
		t.Fatal(err)
	}
	res, err := Sync(ctx, f.o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Waiting) != 0 {
		t.Errorf("waiting = %+v, want none", res.Waiting)
	}
	if len(res.Blocked) != 1 || res.Blocked[0].TaskID != c || !strings.Contains(res.Blocked[0].Reason, "f.txt") {
		t.Fatalf("blocked = %+v, want %s conflicting in f.txt", res.Blocked, c)
	}
	tk, err := s.GetTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.RestackWait != "" {
		t.Errorf("%s = %s with wait %q, want blocked without a wait", c, tk.Status, tk.RestackWait)
	}
}

func TestFanInRestackWaitReturnsAnErrorTellingWhetherAParentMoved(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// a depends on z, which has no branch: after the conflict, telling where a restacks onto
	// fails.
	f := fanInWaitGoalPlan(t, "", true)
	s := f.o.Store
	f.moveMain(t)
	other := store.NewClaimer("run")
	if err := s.ClaimTasks(ctx, other, []string{f.id("a")}); err != nil {
		t.Fatal(err)
	}
	c := f.id("c")
	res, err := Sync(ctx, f.o)
	if err == nil || !strings.Contains(err.Error(), "telling whether a parent has yet to move failed") || !strings.Contains(err.Error(), f.id("z")) {
		t.Fatalf("sync error = %v, want the failure to read %s's branch (waiting %+v, blocked %+v)", err, f.id("z"), res.Waiting, res.Blocked)
	}
	for _, w := range res.Waiting {
		if w.TaskID == c {
			t.Errorf("%s is waiting: %s", c, w.Reason)
		}
	}
	for _, b := range res.Blocked {
		if b.TaskID == c {
			t.Errorf("%s is blocked: %s", c, b.Reason)
		}
	}
	tk, err := s.GetTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified || tk.RestackWait != "" {
		t.Errorf("%s = %s with wait %q, want verified without a wait", c, tk.Status, tk.RestackWait)
	}
}
