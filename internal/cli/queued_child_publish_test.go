package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// queuedChildRepo makes a repo with a bare remote and goal g1 (b depends on a) run to
// verified, with publish = "manual". on_publish appends "<task_id> <base_branch>" per run to
// the returned hook log. extraCfg lines (e.g. publish_stacked) are added to the config.
func queuedChildRepo(t *testing.T, extraCfg string) (root, bare, hookLog string) {
	t.Helper()
	hookLog = filepath.Join(t.TempDir(), "hooks.log")
	script := `d=$(cat); f() { printf '%s' "$d" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }; ` +
		`echo "$(f task_id) $(f base_branch)" >> '` + hookLog + `'`
	root = schedRepoCfg(t, schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}), "")
	path := project.PathsAt(root).Config
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	top := extraCfg + "on_publish = '''" + script + "'''\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(path, append([]byte(top), data...), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Parent and child",
		schedTask{id: "a", file: "a.txt"},
		schedTask{id: "b", file: "b.txt", deps: []string{"a"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	return root, addRemote(t, root), hookLog
}

// queuedChildHookLines is the lines the on_publish hook logged, in order.
func queuedChildHookLines(t *testing.T, hookLog string) []string {
	t.Helper()
	raw, err := os.ReadFile(hookLog)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// queuedChildRun runs mill with an injected clock and millisecond waits and fails the test
// unless it exits 0.
func queuedChildRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	r := runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now: func() time.Time { return now }, KeepWait: wait, MergeWait: wait}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// queuedChildApproved approves goal g1 and checks that a is published and b queued.
func queuedChildApproved(t *testing.T, root, bare, hookLog string) {
	t.Helper()
	r := queuedChildRun(t, root, "review", "approve", "--goal", "g1")
	if !strings.Contains(r.stdout, "publishes when g1/a lands") {
		t.Fatalf("approve output does not say b publishes when g1/a lands:\n%s", r.stdout)
	}
	refs := remoteRefs(t, bare)
	if _, ok := refs["refs/heads/review/g1/a"]; !ok {
		t.Fatal("review/g1/a was not pushed")
	}
	if _, ok := refs["refs/heads/review/g1/b"]; ok {
		t.Fatal("review/g1/b was pushed while its parent is open")
	}
	if got, want := queuedChildHookLines(t, hookLog), []string{"g1/a main"}; !slices.Equal(got, want) {
		t.Fatalf("hook runs after approve = %q, want %q", got, want)
	}
}

// queuedChildAssertOntoBase checks b was published once, onto main, after a landed.
func queuedChildAssertOntoBase(t *testing.T, root, bare, hookLog string) {
	t.Helper()
	s := openTestStore(t, root)
	if st, reason := statusOf(t, s, "g1/a"); st != store.TaskLanded {
		t.Errorf("g1/a = %s %q, want landed", st, reason)
	}
	if got, want := queuedChildHookLines(t, hookLog), []string{"g1/a main", "g1/b main"}; !slices.Equal(got, want) {
		t.Errorf("hook runs = %q, want %q", got, want)
	}
	b, err := s.GetBranch(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if b.PublishedSHA == "" || b.PublishedOnto != "main" {
		t.Fatalf("g1/b published %q onto %q, want a commit onto main", b.PublishedSHA, b.PublishedOnto)
	}
	pub := remoteRefs(t, bare)
	if got := pub["refs/heads/review/g1/b"]; got != b.PublishedSHA {
		t.Fatalf("remote review/g1/b = %s, want the published commit %s", got, b.PublishedSHA)
	}
	if parent := gitC(t, bare, "rev-parse", b.PublishedSHA+"^"); parent != pub["refs/heads/main"] {
		t.Errorf("published commit's parent = %s, want main's tip %s", parent, pub["refs/heads/main"])
	}
}

func TestQueuedChildIsNotPushedWhileItsParentIsOpen(t *testing.T) {
	t.Parallel()
	root, bare, hookLog := queuedChildRepo(t, "")
	queuedChildApproved(t, root, bare, hookLog)
	s := openTestStore(t, root)
	if st, reason := statusOf(t, s, "g1/a"); st != store.TaskPublished {
		t.Errorf("g1/a = %s %q, want published", st, reason)
	}
	b, err := s.GetTask(context.Background(), "g1/b")
	if err != nil || b.Status != store.TaskVerified || !b.Approved {
		t.Errorf("g1/b = %+v (%v), want verified and approved (queued)", b, err)
	}
}

func TestQueuedChildPublishesOntoBaseAfterSync(t *testing.T) {
	t.Parallel()
	root, bare, hookLog := queuedChildRepo(t, "")
	queuedChildApproved(t, root, bare, hookLog)
	mergeReview(t, forge(t, bare), "g1/a")

	queuedChildRun(t, root, "sync")
	queuedChildAssertOntoBase(t, root, bare, hookLog)
	// A second sync publishes nothing again.
	queuedChildRun(t, root, "sync")
	if got := queuedChildHookLines(t, hookLog); len(got) != 2 {
		t.Errorf("hook runs after a second sync = %q, want 2", got)
	}
}

func TestQueuedChildPublishesOntoBaseAfterKeep(t *testing.T) {
	t.Parallel()
	root, bare, hookLog := queuedChildRepo(t, "")
	queuedChildApproved(t, root, bare, hookLog)
	mergeReview(t, forge(t, bare), "g1/a")

	s := openTestStore(t, root)
	queuedChildRun(t, root, "keep", "g1")
	queuedChildAssertOntoBase(t, root, bare, hookLog)
	if b, err := s.GetBranch(context.Background(), "g1/b"); err != nil || b.PublishedOnto != "main" {
		t.Fatalf("g1/b = %+v (%v)", b, err)
	}
	queuedChildRun(t, root, "keep", "g1")
	if got := queuedChildHookLines(t, hookLog); len(got) != 2 {
		t.Errorf("hook runs after a second keep = %q, want 2", got)
	}
}

func TestQueuedChildPublishStackedPublishesOnTheParent(t *testing.T) {
	t.Parallel()
	root, bare, hookLog := queuedChildRepo(t, "publish_stacked = true\n")
	r := queuedChildRun(t, root, "review", "approve", "--goal", "g1")
	if strings.Contains(r.stdout, "publishes when g1/a lands") || !strings.Contains(r.stdout, "into review/g1/a") {
		t.Errorf("approve output = %q, want b published into review/g1/a", r.stdout)
	}
	refs := remoteRefs(t, bare)
	parentPub, childPub := refs["refs/heads/review/g1/a"], refs["refs/heads/review/g1/b"]
	if parentPub == "" || childPub == "" {
		t.Fatalf("remote refs = %v, want review branches for a and b", refs)
	}
	if got := gitC(t, bare, "rev-list", "--parents", "-n1", childPub); got != childPub+" "+parentPub {
		t.Errorf("child parents = %q, want %s", got, parentPub)
	}
	if got, want := queuedChildHookLines(t, hookLog), []string{"g1/a main", "g1/b review/g1/a"}; !slices.Equal(got, want) {
		t.Errorf("hook runs = %q, want %q", got, want)
	}
	if st, reason := statusOf(t, openTestStore(t, root), "g1/b"); st != store.TaskPublished {
		t.Errorf("g1/b = %s %q, want published", st, reason)
	}
}
