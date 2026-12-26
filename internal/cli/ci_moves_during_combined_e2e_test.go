//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests drive `mill run` with the fake runner and a fake forge (a bare remote and hook
// scripts that record their documents): CI is polled and green PRs are marked ready while a
// combined check is held on a barrier, and a CI fixer queued while every agent slot is held
// says which work holds them.

// cmdRepo makes a repo cloned from a bare remote with the fake forge of mkmForge, the fake
// script and the plan of goal g1, runs g1 and publishes its tasks ids. The status hook reports
// every PR a draft that the forge can merge, whatever ready events it got: only the keeper's
// marked-ready event says the PR left its draft state.
func cmdRepo(t *testing.T, g *gates, parallel, script, plan string, ids ...string) (root, bare string, fg *mkmForge) {
	t.Helper()
	fg = &mkmForge{dir: t.TempDir()}
	fg.log = filepath.Join(fg.dir, "docs.log")
	logDoc := `in=$(cat); doc=$(printf '%s' "$in" | tr -d '\n'); printf '%s\n' "$doc" >> '` + fg.log + `'; `
	pub := logDoc + `exit 0`
	bare = filepath.Join(t.TempDir(), "remote.git")
	status := logDoc + `case "$MILL_HOOK_EVENT" in
pr-state) br=$(printf '%s' "$doc" | sed -n 's/.*"branch":"\([^"]*\)".*/\1/p'); st=open
  git -C '` + bare + `' merge-base --is-ancestor "refs/heads/$br" refs/heads/main 2>/dev/null && st=merged
  printf '{"schema":"mill/pr-state@1","number":1,"state":"%s","target":"main","url":""}\n' "$st"; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
status) ;;
*) exit 0;;
esac
id=$(printf '%s' "$doc" | sed -n 's/.*"task_id":"\([^"]*\)".*/\1/p')
f='` + fg.dir + `'/$(echo "$id" | tr / _).state
st=pending; [ -f "$f" ] && st=$(cat "$f")
printf '{"schema":"mill/status@1","state":"%s","url":"","checks":[],"draft":true,"mergeable":"mergeable"}\n' "$st"
`
	pubSh := filepath.Join(fg.dir, "publish.sh")
	statusSh := filepath.Join(fg.dir, "status.sh")
	testenv.WriteExecutable(t, pubSh, []byte(pub))
	testenv.WriteExecutable(t, statusSh, []byte(status))

	gitC(t, t.TempDir(), "init", "-q", "--bare", "--initial-branch=main", bare)
	seed := gitRepo(t)
	gitC(t, seed, "checkout", "-q", "-b", "main")
	gitC(t, seed, "commit", "-q", "--allow-empty", "-m", "initial")
	gitC(t, seed, "remote", "add", "origin", bare)
	gitC(t, seed, "push", "-q", "origin", "main")

	root = filepath.Join(t.TempDir(), "work")
	gitC(t, t.TempDir(), "clone", "-q", bare, root)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
publish = "manual"
` + parallel + `worktree_root = "` + t.TempDir() + `"
on_publish = "sh ` + pubSh + `"
on_update = "sh ` + pubSh + `"
status = "sh ` + statusSh + `"
status_interval = "1ms"
ci_fix = true
hook_timeout = "` + runwHookTimeout + `"

[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(context.Background(), root, "setup"); err != nil {
		t.Fatal(err)
	}
	gitC(t, root, "push", "-q", "origin", "main")
	approvePlan(t, root, "g1", plan)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	s := openTestStore(t, root)
	for _, id := range ids {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
		if st, _ := statusOf(t, s, id); st != store.TaskPublished {
			t.Fatalf("%s = %s, want published", id, st)
		}
	}
	return root, bare, fg
}

// cmdSetConfig replaces line old of the repository's config with new.
func cmdSetConfig(t *testing.T, root, old, new string) {
	t.Helper()
	path := project.PathsAt(root).Config
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), old) {
		t.Fatalf("config lacks %q:\n%s", old, raw)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(raw), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// cmdHoldCombined makes check_cmd wait on barrier "combined" when it runs on a merged state
// that has every file of files, which only a combined check builds. It logs "s" to the
// returned log when such a run starts and "e" when it ends.
func cmdHoldCombined(t *testing.T, root string, g *gates, files ...string) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "combined")
	var conds []string
	for _, f := range files {
		conds = append(conds, "[ -f "+f+" ]")
	}
	check := "if " + strings.Join(conds, " && ") + "; then echo s >> " + testenv.Quote(log) + "; " +
		g.hold("combined") + "; echo e >> " + testenv.Quote(log) + "; fi\n"
	sh := filepath.Join(dir, "check.sh")
	testenv.WriteExecutable(t, sh, []byte(check))
	cmdSetConfig(t, root, `check_cmd = "true"`, "check_cmd = "+strconv.Quote("sh "+sh))
	return log
}

// cmdLog returns the "s" and "e" lines of a barrier log, in order.
func cmdLog(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// cmdStart is loopE2EStart counting the waits of the run's loop in keeps: the loop waits after
// each keeper pass ended. The run's CI poll rounds, which mark green PRs ready, wait as briefly.
func cmdStart(t *testing.T, root string, g *gates, keeps *atomic.Int32) *asyncRun {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ctx, cancel := context.WithCancel(context.Background())
	r := &asyncRun{stdout: &syncBuffer{}, stderr: &syncBuffer{}, done: make(chan int, 1)}
	env := Env{Stdout: r.stdout, Stderr: r.stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now:        func() time.Time { return now },
		KeepWait:   func(ctx context.Context, _ time.Duration) bool { keeps.Add(1); return rwSleep(ctx) },
		MergeWait:  func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		CIPollWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		RunWatch:   true}
	go func() { r.done <- Run(ctx, env, []string{"run"}) }()
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

// cmdMarkedReady lists the heads the marked-ready events of task id were recorded for.
func cmdMarkedReady(t *testing.T, s *store.Store, id string) []string {
	t.Helper()
	evs, err := s.QueryEvents(context.Background(), store.EventQuery{TaskID: id})
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, e := range evs {
		if e.Kind != "marked-ready" {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatalf("marked-ready event %d of %s: %v", e.Seq, id, err)
		}
		heads = append(heads, d.Head)
	}
	return heads
}

func TestCIMovesDuringCombinedCheckAndHoldStopsNewChecks(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	script := schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"})
	plan := schedPlan(t, g, "Two PRs", schedTask{id: "a", file: "a.txt"}, schedTask{id: "b", file: "b.txt"})
	root, _, fg := cmdRepo(t, g, loopE2EParallel, script, plan, "g1/a", "g1/b")
	combined := cmdHoldCombined(t, root, g, "a.txt", "b.txt")
	s := openTestStore(t, root)
	var keeps atomic.Int32
	r := cmdStart(t, root, g, &keeps)

	// The run's keeper pass starts a combined check of a and b, held in its gate.
	waitSched(t, r, "the combined check to start", func() bool { return len(cmdLog(t, combined)) > 0 })

	// CI turns green while the combined check is held: both PRs are marked ready.
	fg.setState(t, "g1/a", "success")
	fg.setState(t, "g1/b", "success")
	for _, id := range []string{"g1/a", "g1/b"} {
		waitSched(t, r, id+" to be marked ready", func() bool {
			return fg.count(t, "ready", id) > 0 && len(cmdMarkedReady(t, s, id)) > 0
		})
		b, err := s.GetBranch(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		if heads := cmdMarkedReady(t, s, id); len(heads) != 1 || heads[0] != b.PublishedSHA {
			t.Errorf("%s marked-ready heads = %v, want one at its published head %s", id, heads, b.PublishedSHA)
		}
	}
	if got := cmdLog(t, combined); len(got) != 1 || got[0] != "s" {
		t.Fatalf("combined check log = %v, want it still held after the PRs were marked ready", got)
	}

	// mill needs lists both as merges, not as drafts, though the forge still reports drafts.
	nr := run(t, root, nil, "needs")
	if nr.code != ExitOK || strings.Contains(nr.stdout, "still a draft") {
		t.Errorf("needs while the combined check is held = %+v, want no draft wait", nr)
	}
	merges := map[string]needs.Item{}
	for _, it := range cnwItemsKind(t, root, needs.KindMerge) {
		merges[it.TaskID] = it
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		it, ok := merges[id]
		if !ok || !it.Mergeable || it.Info || it.What != "review and merge" {
			t.Errorf("needs merge item of %s = %+v (listed %v), want a mergeable review and merge\n%s", id, it, ok, nr.stdout)
		}
	}
	if got := cmdLog(t, combined); len(got) != 1 {
		t.Fatalf("combined check log = %v, want it still held while mill needs ran", got)
	}

	// The remote becomes unreachable, then the held check ends: no combined check starts again.
	chHoldUnreachable(t, root)
	g.release(t, "combined")
	waitSched(t, r, "the held combined check to end", func() bool { return len(cmdLog(t, combined)) == 2 })
	const deferred = "combined check deferred: unreachable: origin cannot be reached"
	waitSched(t, r, "a combined check to be deferred", func() bool { return strings.Contains(r.stdout.String(), deferred) })
	// The run's loop waits only after a keeper pass ended: after four more waits, passes that
	// started after the held check ended reached their combined check.
	seen := keeps.Load()
	waitSched(t, r, "four more keeper passes", func() bool { return keeps.Load() >= seen+4 })
	if got := cmdLog(t, combined); len(got) != 2 {
		t.Fatalf("combined check log = %v, want no combined check started while the unreachable hold is set\n%s", got, r.stdout)
	}
}

// cmdRoomForKeeperWork has two agent slots and room for a third item in flight: a CI fix is
// claimed while two tasks hold both slots, and waits for one.
const cmdRoomForKeeperWork = "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 3\n"

func TestCIMovesDuringCombinedQueuedCIFixWaitsNamingSlotHolders(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	agents := filepath.Join(t.TempDir(), "agents")
	held := func(file string) string {
		return `{"implementer": [{"shell": ` + rmrShell(t, agents, g.dir, "slots") + `, "files": {"` + file + `": "x\n"},
  "output": {"summary": "s", "files_changed": [], "notes": ""}}],
 "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	}
	script := `{"tasks": {"g1/c": ` + taskSteps(`{"c.txt": "x\n"}`) + `, "g2/x": ` + held("x.txt") + `, "g2/y": ` + held("y.txt") + `}}`
	root, _, fg := cmdRepo(t, g, cmdRoomForKeeperWork, script, schedPlan(t, g, "Red PR", schedTask{id: "c", file: "c.txt"}), "g1/c")
	// c's CI is red; g2's two tasks hold both agent slots, their implementers held on a barrier.
	fg.setState(t, "g1/c", "failure")
	approvePlan(t, root, "g2", schedPlan(t, g, "Slot holders", schedTask{id: "x", file: "x.txt"}, schedTask{id: "y", file: "y.txt"}))
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	waitSched(t, r, "g2/x and g2/y to hold both agent slots", func() bool {
		most, started := rmrMaxConcurrent(t, agents)
		return most == 2 && started == 2
	})
	const want = "g1     waiting: CI fixer for g1/c (waiting for an agent slot: held by g2/x, g2/y)\n"
	var out string
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("mill needs last printed:\n%s", out)
		}
	})
	waitSched(t, r, "mill needs to show c's CI fixer waiting on g2/x and g2/y", func() bool {
		out = run(t, root, nil, "needs").stdout
		return strings.Contains(out, want)
	})
	if most, started := rmrMaxConcurrent(t, agents); most != 2 || started != 2 || strings.Contains(strings.Join(cmdLog(t, agents), " "), "e") {
		t.Fatalf("agents most=%d started=%d, want g2/x and g2/y still holding both slots:\n%s", most, started, out)
	}
	s := openTestStore(t, root)
	q, err := s.KeeperWorkQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].Kind != store.KeeperWorkCIFix || q[0].TaskID != "g1/c" || !q[0].StartedAt.IsZero() {
		t.Fatalf("keeper work = %+v, want c's CI fix claimed and not started", q)
	}
}
