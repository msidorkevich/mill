package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// lmcEnv is a published stack g1/a <- g1/c <- g1/gc whose gate logs every run to marker,
// with a status hook that reports pending CI.
type lmcEnv struct {
	*ksmEnv
	marker string
}

// lmcSetup publishes g1/a, its child g1/c and its grandchild g1/gc (each with a commit of
// its own), merges g1/a's review into main and moves main on, so that the next pass lands
// g1/a and moves g1/c off its branch. restackGate sets restack_gate.
func lmcSetup(t *testing.T, restackGate string) *lmcEnv {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "gate-runs")
	spec := func(id, dep string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "add " + id,
			Acceptance: []string{id + " exists"}, Owns: []string{}, Size: "S", DependsOn: []string{dep}}
	}
	e := setupWith(t, "echo run >> '"+marker+"'", runner.Script{}, spec("c", "a"), spec("gc", "c"))
	e.o.Claimer = store.NewClaimer("keep")
	e.o.GateSlotPoll = pipelinedRestackPoll
	e.o.Cfg.CleanOnLand = "off"
	ctx := context.Background()
	base, baseSHA := "mill/"+taskID, e.head
	for _, id := range []string{"g1/c", "g1/gc"} {
		_, l := store.SplitTaskID(id)
		wt := filepath.Join(t.TempDir(), l)
		name := "mill/" + id
		git(t, e.root, "worktree", "add", "-q", "-b", name, wt, baseSHA)
		head := writeCommit(t, wt, l+".txt", l+"\n", "work on "+l)
		if err := e.o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: base, BaseSHA: baseSHA,
			StartSHA: baseSHA, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.o.Store.AppendEvent(ctx, "task-verdict", "g1", id, map[string]any{"attempt": 1, "head": head,
			"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, e.o.Store, id, store.TaskVerified)
		base, baseSHA = name, head
	}
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", e.bare, forge)
	ke := &ksmEnv{env: e, forge: forge}
	for _, id := range []string{taskID, "g1/c", "g1/gc"} {
		ke.ksmPublish(t, id)
	}
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	status, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "pending", URL: "https://example.test/pr/1", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(t.TempDir(), "status.json")
	if err := os.WriteFile(script, append(status, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	// It answers pr-state with an open pull request and the CI status with pending.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"pr-state"'*) echo '{"schema":"mill/pr-state@1","state":"open","number":1,"target":"main","url":"https://example.test/pr/1"}';; *'"pr-comments"'*) exit 64;; *) cat '` + script + `';; esac`
	e.o.Cfg.RestackGate = restackGate
	e.o.Pipeline.Cfg = e.o.Cfg
	// The parent's review merges, and main moves on, so its child is moved onto main.
	ke.ksmMerge(t, publish.ReviewRef(taskID), "main")
	git(t, forge, "checkout", "-q", "-B", "main", "origin/main")
	writeCommit(t, forge, "other.txt", "main moves on\n", "main moves on")
	git(t, forge, "push", "-q", "origin", "main")
	return &lmcEnv{ksmEnv: ke, marker: marker}
}

// lmcGateRuns counts the gate command's runs.
func (e *lmcEnv) lmcGateRuns(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(e.marker)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "run\n")
}

// lmcBranch is the branch row of task id.
func lmcBranch(t *testing.T, s *store.Store, id string) store.Branch {
	t.Helper()
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// lmcRemote is the remote review branch of task id.
func (e *lmcEnv) lmcRemote(t *testing.T, id string) string {
	t.Helper()
	return git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(id))
}

func TestLandedParentMovesChildrenOntoBaseAndRepublishesWithCIGate(t *testing.T) {
	t.Parallel()
	e := lmcSetup(t, "ci")
	ctx := context.Background()
	before := lmcBranch(t, e.o.Store, "g1/c")
	res, err := Pass(ctx, e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s, want landed\n%s", taskID, tk.Status, e.out)
	}
	for _, id := range []string{"g1/c", "g1/gc"} {
		tk := mergeRecheckStatus(t, e.o.Store, id)
		if !store.IsPublished(tk.Status) {
			t.Errorf("%s is %s (%s), want published\n%s", id, tk.Status, tk.Reason, e.out)
		}
		if n := lcpEvents(t, e.o.Store, id, GateDeferredToCIEvent, 0); n != 1 {
			t.Errorf("%s: %d gate-deferred-to-ci events, want 1\n%s", id, n, e.out)
		}
		br := lmcBranch(t, e.o.Store, id)
		if remote := e.lmcRemote(t, id); remote != br.PublishedSHA {
			t.Errorf("%s: review branch at %s, recorded %s\n%s", id, remote, br.PublishedSHA, e.out)
		}
	}
	br := lmcBranch(t, e.o.Store, "g1/c")
	if br.Base != "main" || br.HeadSHA == before.HeadSHA || br.PublishedSHA == before.PublishedSHA {
		t.Fatalf("g1/c branch = %+v, before %+v; want moved onto main and re-published\n%s", br, before, e.out)
	}
	if n := e.lmcGateRuns(t); n != 0 {
		t.Errorf("gate runs = %d, want none (CI checks)\n%s", n, e.out)
	}
	if len(res.Queued) != 0 || len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 {
		t.Errorf("queued %+v, blocked %+v, sync blocked %+v\n%s", res.Queued, res.Blocked, res.Sync.Blocked, e.out)
	}
}

func TestLandedParentMovesChildrenAndQueuesGateWithLocalGate(t *testing.T) {
	t.Parallel()
	e := lmcSetup(t, "local")
	e.o.QueueWork = true
	ctx := context.Background()
	before := map[string]store.Branch{}
	for _, id := range []string{"g1/c", "g1/gc"} {
		before[id] = lmcBranch(t, e.o.Store, id)
	}
	res, err := Pass(ctx, e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s, want landed\n%s", taskID, tk.Status, e.out)
	}
	br := lmcBranch(t, e.o.Store, "g1/c")
	if br.Base != "main" || br.HeadSHA == before["g1/c"].HeadSHA {
		t.Fatalf("g1/c branch = %+v; want moved onto main\n%s", br, e.out)
	}
	if n := e.lmcGateRuns(t); n != 0 {
		t.Errorf("gate runs = %d, want none in the pass\n%s", n, e.out)
	}
	// The child's gate is queued; the grandchild is not gated onto a child still to be
	// re-published: it is left for the child's work.
	if len(res.Queued) != 1 || res.Queued[0].TaskID != "g1/c" || res.Queued[0].Kind != store.KeeperWorkGate {
		t.Fatalf("queued = %+v, want only the gate of g1/c\n%s", res.Queued, e.out)
	}
	q, err := e.o.Store.KeeperWorkQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range q {
		if w.TaskID == "g1/gc" {
			t.Errorf("keeper work queued for g1/gc: %+v", w)
		}
	}
	for _, id := range []string{"g1/c", "g1/gc"} {
		if remote := e.lmcRemote(t, id); remote != before[id].PublishedSHA {
			t.Errorf("%s re-published in the pass (review branch %s, was %s)\n%s", id, remote, before[id].PublishedSHA, e.out)
		}
		if n := lcpEvents(t, e.o.Store, id, GateDeferredToCIEvent, 0); n != 0 {
			t.Errorf("%s: %d gate-deferred-to-ci events, want none\n%s", id, n, e.out)
		}
	}
	if !strings.Contains(e.out.String(), "g1/gc: not gated yet: its parent g1/c") {
		t.Errorf("no line leaving g1/gc for its parent's work:\n%s", e.out)
	}
	if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 {
		t.Errorf("blocked %+v, sync blocked %+v\n%s", res.Blocked, res.Sync.Blocked, e.out)
	}
}

// lmcHoldHost holds the first command started in the child's worktree after its move (its
// gate) until release is closed, telling started first.
type lmcHoldHost struct {
	host.Host
	wt, head string
	started  chan<- string
	release  <-chan struct{}
	hold     context.Context
	once     sync.Once
}

func (h *lmcHoldHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	if spec.Dir == h.wt {
		if head, err := gitx.RevParse(ctx, h.wt, "HEAD"); err == nil && head != h.head {
			h.once.Do(func() {
				h.started <- "gate"
				select {
				case <-h.release:
				case <-h.hold.Done():
				}
			})
		}
	}
	return h.Host.Start(ctx, spec)
}

// The parent, re-published at its new head, lands while its child's gate runs after the
// child's move onto it: the child's re-publish is not refused for its landed parent; the child
// is moved again, onto the base branch, and re-published there.
func TestLandedParentMovesChildrenWhenParentLandsDuringChildsMove(t *testing.T) {
	t.Parallel()
	// Main conflicts with the parent: the pass restacks it with the resolver, then moves the
	// child onto its new head.
	e := ldpSetup(t)
	e.o.MergeRecheckInterval = -1
	ctx := context.Background()
	parentBefore := lmcBranch(t, e.o.Store, taskID)
	before := lmcBranch(t, e.o.Store, ksmChild)
	events := make(chan string, 2)
	release := make(chan struct{})
	e.o.Host = &lmcHoldHost{Host: e.o.Host, wt: before.Worktree, head: before.HeadSHA, started: events,
		release: release, hold: testenv.HangContext(t)}
	type passResult struct {
		res Result
		err error
	}
	done := make(chan passResult, 1)
	go func() {
		res, err := Pass(ctx, e.o)
		done <- passResult{res, err}
		events <- "done"
	}()
	if ev := testenv.Receive(t, "the child's gate to start", events); ev != "gate" {
		r := <-done
		t.Fatalf("the pass ended (%v) without gating the moved child\n%s", r.err, e.out)
	}
	testenv.Eventually(t, "the parent to be re-published at its new head", func() bool {
		br := lmcBranch(t, e.o.Store, taskID)
		return br.PublishedSHA != parentBefore.PublishedSHA && br.HeadSHA != parentBefore.HeadSHA
	})
	if err := ldpLand(ctx, e.o.Store, e.o.Claimer, taskID); err != nil {
		close(release)
		t.Fatalf("land the parent: %v", err)
	}
	close(release)
	r := testenv.Receive(t, "the pass to end", done)
	if r.err != nil {
		t.Fatalf("Pass: %v\n%s", r.err, e.out)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Errorf("parent is %s (%s), want landed", tk.Status, tk.Reason)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, ksmChild); !store.IsPublished(tk.Status) {
		t.Errorf("child is %s (%s), want published\n%s", tk.Status, tk.Reason, e.out)
	}
	br := lmcBranch(t, e.o.Store, ksmChild)
	if br.Base != "main" || br.PublishedSHA == before.PublishedSHA {
		t.Errorf("child branch = %+v, before %+v; want moved onto main and re-published\n%s", br, before, e.out)
	}
	if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(ksmChild)); remote != br.PublishedSHA {
		t.Errorf("child review branch at %s, recorded %s\n%s", remote, br.PublishedSHA, e.out)
	}
	for _, b := range r.res.Blocked {
		t.Errorf("blocked %s: %s", b.TaskID, b.Reason)
	}
	for _, b := range r.res.Sync.Blocked {
		t.Errorf("sync blocked %+v", b)
	}
	for _, bad := range []string{"refus", "cannot change status from landed", "claim is not held"} {
		if strings.Contains(e.out.String(), bad) {
			t.Errorf("output names %q:\n%s", bad, e.out)
		}
	}
}
