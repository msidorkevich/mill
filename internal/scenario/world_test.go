package scenario

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// scnBase is the base branch of the world's repository.
const scnBase = "master"

// scnTasks are the local ids of the goal's tasks in plan order, with their dependencies: the
// stacked chain a <- b <- c, the sibling e and the fan-in task d on a and e.
var scnTasks = []struct {
	id   string
	deps []string
}{{"a", nil}, {"b", []string{"a"}}, {"c", []string{"b"}}, {"e", nil}, {"d", []string{"a", "e"}}}

// scnStep is one operator or pass step the world ran: its name, the result it returned (nil
// for an operator step) and its error.
type scnStep struct {
	Name   string
	Result any
	Err    error
}

// world is a temporary repository with a bare remote and a fake forge, and one goal of
// verified tasks, all published but the fan-in task d (it waits for a to land). The forge is a clone of the remote that merges reviews into
// master, plus a publish hook and a status hook (run as `sh <script>`) that keep the pull
// requests and the CI state of each commit in files under the forge's state directory. The
// passes run with a clock that moves a second on every read and millisecond poll intervals,
// so every re-check fetches the remote again and nothing waits.
type world struct {
	t     *testing.T
	root  string // the repository
	bare  string // its remote
	forge string // the forge's clone of the remote
	state string // the forge's pull requests (prs/) and CI states (ci/)
	home  string
	goal  string
	ids   map[string]string // local id -> task id

	s     *store.Store
	cfg   config.Config
	paths project.Paths
	host  host.Host
	pipe  *pipeline.Pipeline
	fake  *runner.Fake
	now   func() time.Time
	out   bytes.Buffer
	errs  bytes.Buffer

	steps []scnStep

	mu sync.Mutex
	// armed runs once, at the next re-check of a sync or keeper pass; armedErr is its error
	// and armedRan reports whether it ran.
	armed    func() error
	armedErr error
	armedRan bool
}

// scnTmplRepos holds the repositories every world starts from: work, on scnBase with its
// first commit pushed to origin, its bare remote remote.git and the forge's clone of it.
var scnTmplRepos = testenv.NewRepoTemplate(scnTmplBuild)

// scnTmplBuild makes the repositories of scnTmplRepos in dir.
func scnTmplBuild(dir string) error {
	w := &world{} // for its git and commit helpers, which use no field
	root, bare := filepath.Join(dir, "work"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if _, err := w.git(root, "init", "-q", "-b", scnBase); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		return err
	}
	if _, err := w.git(root, "add", ".gitignore"); err != nil {
		return err
	}
	if _, err := w.commit(root, "base.txt", "base\n", "init"); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "--bare", bare},
		{"remote", "add", "origin", bare},
		{"push", "-q", "origin", scnBase},
		{"clone", "-q", bare, filepath.Join(dir, "forge")},
	} {
		if _, err := w.git(root, args...); err != nil {
			return err
		}
	}
	return nil
}

// scnWorld builds the world and publishes every task of the goal but the fan-in task d.
func scnWorld(t *testing.T) *world {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	w := &world{t: t, home: t.TempDir(), ids: map[string]string{}, now: scnClock()}
	repos := scnTmplRepos.Copy(t)
	w.root = filepath.Join(repos, "work")
	w.bare = filepath.Join(repos, "remote.git")
	w.forge = filepath.Join(repos, "forge")
	dir := t.TempDir()
	w.state = filepath.Join(dir, "forge-state")
	for _, d := range []string{filepath.Join(w.state, "prs"), filepath.Join(w.state, "ci"), filepath.Join(dir, "hooks")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	base, err := w.git(w.root, "rev-parse", "HEAD")
	w.must(base, err)

	w.paths = project.PathsAt(w.root)
	w.paths.DB = filepath.Join(t.TempDir(), "mill.db")
	if err := os.MkdirAll(w.paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	w.s, err = store.Open(ctx, w.paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.s.Close() })

	pl := plan.Plan{Goal: "scenario"}
	for _, tk := range scnTasks {
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: tk.id, Title: "Task " + tk.id, Kind: "implement", Spec: "write " + tk.id,
			Acceptance: []string{tk.id + " exists"}, Owns: []string{}, Size: "S", DependsOn: tk.deps})
	}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := w.s.CreateGoal(ctx, "scenario", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	w.goal = g.ID
	for _, tk := range scnTasks {
		w.ids[tk.id] = g.ID + "/" + tk.id
	}

	w.cfg = config.Default()
	w.cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	w.cfg.BaseBranch = scnBase
	w.cfg.Remote = "origin"
	w.cfg.CheckCmd = "true"
	w.cfg.Publish = "manual"
	w.cfg.WorktreeRoot = t.TempDir()
	w.cfg.Runner.Kind = "fake"
	w.cfg.Runner.FakeScript = "unused"
	// Gates and hooks here must succeed: they get as long as the test binary, so no loaded
	// machine reaches their timeout.
	w.cfg.GateTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	w.cfg.GateCheckBase = false
	w.cfg.CleanOnLand = "off"
	w.cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	w.cfg.StatusInterval = config.Duration{Duration: time.Millisecond}
	w.cfg.WatchInterval = config.Duration{Duration: time.Millisecond}
	w.cfg.GateLoadWait = config.Duration{Duration: time.Millisecond}
	pub := w.scnHook(t, filepath.Join(dir, "hooks", "publish.sh"), scnPublishHook)
	w.cfg.OnPublish, w.cfg.OnUpdate = pub, pub
	w.cfg.Status = w.scnHook(t, filepath.Join(dir, "hooks", "status.sh"), scnStatusHook)

	w.fake = runner.NewFake(runner.Script{})
	w.host = host.NewExec()
	w.pipe = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: w.s, Runner: w.fake, Host: w.host, Cfg: w.cfg, Paths: w.paths, Home: w.home, Out: &w.out}

	w.scnBranches(t, base)
	for _, tk := range scnTasks {
		// A fan-in task publishes only once every dependency but the one it is stacked on has
		// landed: d stays verified until a lands, and a keeper pass publishes it then.
		if len(tk.deps) > 1 {
			continue
		}
		if _, err := publish.Publish(ctx, publish.Options{Store: w.s, Cfg: w.cfg, Paths: w.paths, Host: w.host,
			TaskID: w.ids[tk.id]}); err != nil {
			t.Fatalf("publish %s: %v", tk.id, err)
		}
	}
	return w
}

// scnBranches gives every task a verified branch: a off master, b on a, c on b, e off master
// and d on e (its deepest parent) with a merged in.
func (w *world) scnBranches(t *testing.T, base string) {
	t.Helper()
	ctx := context.Background()
	heads := map[string]string{}
	for _, tk := range scnTasks {
		id := w.ids[tk.id]
		name := "mill/" + id
		wt := filepath.Join(t.TempDir(), tk.id)
		onto, ontoSHA := scnBase, base
		if n := len(tk.deps); n > 0 {
			onto, ontoSHA = "mill/"+w.ids[tk.deps[n-1]], heads[tk.deps[n-1]]
		}
		w.must(w.git(w.root, "worktree", "add", "-q", "-b", name, wt, ontoSHA))
		start := ontoSHA
		for _, dep := range tk.deps[:max(len(tk.deps)-1, 0)] {
			w.must(w.git(wt, "merge", "-q", "--no-ff", "-m", "mill: merge mill/"+w.ids[dep]+" into "+name, "mill/"+w.ids[dep]))
			s, err := w.git(wt, "rev-parse", "HEAD")
			w.must(s, err)
			start = s
		}
		head, err := w.commit(wt, tk.id+".txt", tk.id+"\n", "work on "+tk.id)
		w.must(head, err)
		heads[tk.id] = head
		if err := w.s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: onto, BaseSHA: ontoSHA, StartSHA: start,
			HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.s.AppendEvent(ctx, "task-verdict", w.goal, id, map[string]any{"attempt": 1, "head": head,
			"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, w.s, id, store.TaskVerified)
		// Gate the head through the real publish gate path, so the task has a task-gate event
		// with the tree it gated before anything publishes it.
		task, err := w.s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		br, err := w.s.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		g, err := publish.GateAtHead(ctx, publish.Options{Store: w.s, Cfg: w.cfg, Paths: w.paths, Host: w.host, TaskID: id}, task, br, "publish")
		if err != nil {
			t.Fatalf("gate %s: %v", tk.id, err)
		}
		if !g.Passed {
			t.Fatalf("gate %s failed at %s: %+v", tk.id, head, g)
		}
	}
}

// scnPublishHook opens a pull request for the review branch on stdin, or retargets the open
// one, and prints its URL. STATE is the forge's state directory.
const scnPublishHook = `q=$(cat)
field() { printf '%s\n' "$q" | sed -n 's/.*"'"$1"'":"\([^"]*\)".*/\1/p'; }
prs=STATE/prs
key=$(field review_branch | tr / _)
if [ ! -f "$prs/$key.number" ]; then
	n=$(ls "$prs" | grep -c '\.number$')
	echo $((n + 1)) > "$prs/$key.number"
	echo open > "$prs/$key.state"
fi
field base_branch > "$prs/$key.target"
echo "https://forge.test/acme/widgets/pull/$(cat "$prs/$key.number")"
`

// scnStatusHook answers the forge queries from the pull requests under STATE/prs and the
// status of a published commit from STATE/ci/<sha> (pending when the file is missing).
const scnStatusHook = `q=$(cat)
field() { printf '%s\n' "$q" | sed -n 's/.*"'"$1"'":"\([^"]*\)".*/\1/p'; }
st=STATE
case "$MILL_HOOK_EVENT" in
pr-state)
	key=$(field branch | tr / _)
	if [ -f "$st/prs/$key.number" ]; then
		n=$(cat "$st/prs/$key.number")
		printf '{"schema":"mill/pr-state@1","number":%s,"state":"%s","target":"%s","url":"https://forge.test/acme/widgets/pull/%s"}\n' \
			"$n" "$(cat "$st/prs/$key.state")" "$(cat "$st/prs/$key.target")" "$n"
	else
		echo '{"schema":"mill/pr-state@1","number":0,"state":"none","target":"","url":""}'
	fi
	;;
pr-list)
	echo '{"schema":"mill/pr-list@1","prs":[]}'
	;;
status)
	sha=$(field head_sha)
	state=pending
	if [ -f "$st/ci/$sha" ]; then state=$(cat "$st/ci/$sha"); fi
	printf '{"schema":"mill/status@1","state":"%s","checks":[{"name":"ci","state":"%s","summary":"ci is %s"}]}\n' "$state" "$state" "$state"
	;;
*)
	echo "the fake forge does not answer $MILL_HOOK_EVENT" >&2
	exit 2
	;;
esac
`

// scnHook writes body, with STATE replaced by the forge's state directory, to path and returns
// the command that runs it: `sh <path>`, which reads the script instead of exec'ing a fresh file.
func (w *world) scnHook(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(body, "STATE", testenv.Quote(w.state))), 0o644); err != nil {
		t.Fatal(err)
	}
	return "sh " + testenv.Quote(path)
}

// scnClock is a clock that starts at the epoch and moves a second on every read.
func scnClock() func() time.Time {
	var mu sync.Mutex
	now := time.Unix(0, 0)
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Second)
		return now
	}
}

func (w *world) git(dir string, args ...string) (string, error) {
	return gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
}

func (w *world) commit(dir, name, content, msg string) (string, error) {
	if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
		return "", err
	}
	if _, err := w.git(dir, "add", name); err != nil {
		return "", err
	}
	if _, err := w.git(dir, "commit", "-q", "-m", msg); err != nil {
		return "", err
	}
	return w.git(dir, "rev-parse", "HEAD")
}

// must fails the test on a setup error.
func (w *world) must(_ string, err error) {
	w.t.Helper()
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) record(name string, res any, err error) {
	w.steps = append(w.steps, scnStep{Name: name, Result: res, Err: err})
}

func (w *world) id(task string) (string, error) {
	id, ok := w.ids[task]
	if !ok {
		return "", fmt.Errorf("the world has no task %q", task)
	}
	return id, nil
}

// prKey is the name of the files of a review branch's pull request under the forge's prs/.
func prKey(branch string) string { return strings.ReplaceAll(branch, "/", "_") }

// mergePR has the forge merge the review of task into master with a merge commit and mark its
// pull request merged. A review stacked on another brings its parent's commits along.
func (w *world) mergePR(task string) error {
	err := w.merge(task)
	w.record("mergePR "+task, nil, err)
	return err
}

func (w *world) merge(task string) error {
	id, err := w.id(task)
	if err != nil {
		return err
	}
	src := publish.ReviewRef(id)
	for _, args := range [][]string{
		{"fetch", "-q", "--prune", "origin"},
		{"checkout", "-q", "-B", scnBase, "origin/" + scnBase},
		{"merge", "-q", "--no-ff", "-m", "Merge " + src, "origin/" + src},
		{"push", "-q", "origin", scnBase},
	} {
		if _, err := w.git(w.forge, args...); err != nil {
			return fmt.Errorf("merge the review of %s on the forge: %w", task, err)
		}
	}
	key := prKey(src)
	if _, err := os.Stat(filepath.Join(w.state, "prs", key+".number")); err != nil {
		return fmt.Errorf("the forge has no pull request for %s: %w", src, err)
	}
	return os.WriteFile(filepath.Join(w.state, "prs", key+".state"), []byte("merged\n"), 0o644)
}

// ciRed has the forge's CI fail on the published commit of task.
func (w *world) ciRed(task string) error {
	err := w.setCI(task, "failure")
	w.record("ciRed "+task, nil, err)
	return err
}

// ciGreen has the forge's CI pass on the published commit of task.
func (w *world) ciGreen(task string) error {
	err := w.setCI(task, "success")
	w.record("ciGreen "+task, nil, err)
	return err
}

func (w *world) setCI(task, state string) error {
	id, err := w.id(task)
	if err != nil {
		return err
	}
	br, err := w.s.GetBranch(context.Background(), id)
	if err != nil {
		return err
	}
	if br.PublishedSHA == "" {
		return fmt.Errorf("%s has no published commit to set CI %s on", task, state)
	}
	return os.WriteFile(filepath.Join(w.state, "ci", br.PublishedSHA), []byte(state+"\n"), 0o644)
}

// pushToMaster pushes an unrelated commit to master from the forge's clone.
func (w *world) pushToMaster() error {
	err := func() error {
		for _, args := range [][]string{{"fetch", "-q", "--prune", "origin"}, {"checkout", "-q", "-B", scnBase, "origin/" + scnBase}} {
			if _, err := w.git(w.forge, args...); err != nil {
				return fmt.Errorf("update the forge's %s: %w", scnBase, err)
			}
		}
		name := fmt.Sprintf("unrelated-%d.txt", len(w.steps))
		if _, err := w.commit(w.forge, name, "unrelated\n", "unrelated "+name); err != nil {
			return fmt.Errorf("commit %s on the forge: %w", name, err)
		}
		if _, err := w.git(w.forge, "push", "-q", "origin", scnBase); err != nil {
			return fmt.Errorf("push %s from the forge: %w", scnBase, err)
		}
		return nil
	}()
	w.record("pushToMaster", nil, err)
	return err
}

// mergeDuringRecheck arms the re-check seam: the next sync (between a decision and its
// re-check, syncer.Options.BeforeAct) or keeper pass (at the fetch before its first re-check)
// has the forge merge task before it acts.
func (w *world) mergeDuringRecheck(task string) error {
	_, err := w.id(task)
	if err == nil {
		w.mu.Lock()
		w.armed, w.armedErr, w.armedRan = func() error { return w.merge(task) }, nil, false
		w.mu.Unlock()
	}
	w.record("mergeDuringRecheck "+task, nil, err)
	return err
}

// fire runs the armed step once.
func (w *world) fire() {
	w.mu.Lock()
	fn := w.armed
	w.armed = nil
	w.mu.Unlock()
	if fn == nil {
		return
	}
	err := fn()
	w.mu.Lock()
	w.armedErr, w.armedRan = err, true
	w.mu.Unlock()
}

// scnErrArmedNotRun is the error of a pass that ended with an armed step that never ran: the
// pass re-checked nothing, so the merge mergeDuringRecheck asked for did not happen.
var scnErrArmedNotRun = errors.New("the armed merge did not run: the pass re-checked no action; the task is not merged")

// armedResult is the error of a step armed for the pass that just ended: the step's own error
// when it ran, scnErrArmedNotRun when it never ran. It disarms the step either way.
func (w *world) armedResult() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var err error
	switch {
	case w.armed != nil && !w.armedRan:
		err = scnErrArmedNotRun
	case w.armedErr != nil:
		err = fmt.Errorf("merge at the re-check: %w", w.armedErr)
	}
	w.armed, w.armedErr, w.armedRan = nil, nil, false
	return err
}

// sync runs syncer.Sync.
func (w *world) sync() error {
	w.out.Reset()
	res, err := syncer.Sync(context.Background(), syncer.Options{Store: w.s, Cfg: w.cfg, Paths: w.paths, Host: w.host,
		Out: &w.out, Stderr: &w.errs, Now: w.now, Home: w.home, GateSlotPoll: time.Millisecond,
		MergeRecheckInterval: time.Millisecond, BeforeAct: func(reconcile.Action) { w.fire() }})
	err = errors.Join(err, w.armedResult())
	w.record("sync", res, err)
	return err
}

// keeperPass runs keeper.Pass.
func (w *world) keeperPass() error {
	w.out.Reset()
	res, err := keeper.Pass(context.Background(), keeper.Options{Store: w.s, Cfg: w.cfg, Paths: w.paths, Host: w.host,
		Pipeline: w.pipe, Out: &w.out, Stderr: &w.errs, Now: w.now, Claimer: store.NewClaimer("keep"),
		GateSlotPoll: time.Millisecond, LoadPoll: time.Millisecond, MergeRecheckInterval: time.Millisecond,
		Fetch: func(ctx context.Context, dir, remote string) error {
			w.fire()
			return gitx.Fetch(ctx, dir, remote)
		}})
	err = errors.Join(err, w.armedResult())
	w.record("keeperPass", res, err)
	return err
}

// mergeCheck runs mergewatch.Check for the goal.
func (w *world) mergeCheck() error {
	res, err := mergewatch.Check(context.Background(), mergewatch.Options{Store: w.s, Cfg: w.cfg, Paths: w.paths,
		Goal: w.goal, Out: &w.out, Now: w.now})
	w.record("mergeCheck", res, err)
	return err
}

// events reads the goal's event records from the store, oldest first: what `mill events
// --goal` streams.
func (w *world) events() ([]store.Event, error) {
	return w.s.QueryEvents(context.Background(), store.EventQuery{GoalID: w.goal})
}

// scnCount counts the events of kind for each local task.
func (w *world) scnCount(t *testing.T, kind string) map[string]int {
	t.Helper()
	evs, err := w.events()
	if err != nil {
		t.Fatal(err)
	}
	local := map[string]string{}
	for l, id := range w.ids {
		local[id] = l
	}
	n := map[string]int{}
	for _, ev := range evs {
		if ev.Kind == kind && local[ev.TaskID] != "" {
			n[local[ev.TaskID]]++
		}
	}
	return n
}

// scnDo fails the test when a step fails.
func (w *world) scnDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v\nout:\n%s\nstderr:\n%s", w.steps[len(w.steps)-1].Name, err, w.out.String(), w.errs.String())
	}
}

func TestScenarioWorldMergesAndLandsStack(t *testing.T) {
	t.Parallel()
	w := scnWorld(t)
	for i, l := range []string{"a", "b", "c"} {
		w.scnDo(t, w.mergePR(l))
		w.scnDo(t, w.sync())
		landed := w.scnCount(t, "task-landed")
		for _, done := range []string{"a", "b", "c"}[:i+1] {
			if landed[done] != 1 {
				t.Errorf("after merging %s: task-landed events of %s = %d, want 1\n%s", l, done, landed[done], w.out.String())
			}
		}
	}
	landed := w.scnCount(t, "task-landed")
	for _, l := range []string{"d", "e"} {
		if landed[l] != 0 {
			t.Errorf("task-landed events of unmerged %s = %d, want 0", l, landed[l])
		}
	}
}

func TestScenarioWorldChildBeforeParent(t *testing.T) {
	t.Parallel()
	w := scnWorld(t)
	for _, l := range []string{"c", "b", "a"} {
		w.scnDo(t, w.mergePR(l))
	}
	w.scnDo(t, w.keeperPass())
	landed := w.scnCount(t, "task-landed")
	for _, l := range []string{"a", "b", "c"} {
		if landed[l] != 1 {
			t.Errorf("task-landed events of %s = %d, want 1\n%s", l, landed[l], w.out.String())
		}
	}
}

func TestScenarioWorldMergeDuringRecheckLandsTaskOnce(t *testing.T) {
	t.Parallel()
	for _, pass := range []string{"sync", "keeperPass"} {
		t.Run(pass, func(t *testing.T) {
			t.Parallel()
			w := scnWorld(t)
			run := w.sync
			if pass == "keeperPass" {
				run = w.keeperPass
			}
			// The forge merges a between the pass's decision on a's stack and its action: the
			// pass sees a merged, not open, and skips b instead of acting on the stale decision.
			w.scnDo(t, w.mergeDuringRecheck("a"))
			w.scnDo(t, run())
			st, err := os.ReadFile(filepath.Join(w.state, "prs", prKey(publish.ReviewRef(w.ids["a"]))+".state"))
			if err != nil || strings.TrimSpace(string(st)) != "merged" {
				t.Fatalf("a's pull request after the pass = %q (%v), want merged at the re-check", st, err)
			}
			w.scnDo(t, run())
			landed := w.scnCount(t, "task-landed")
			if landed["a"] != 1 {
				t.Errorf("task-landed events of a = %d, want 1\n%s", landed["a"], w.out.String())
			}
		})
	}
}

func TestScenarioWorldArmedMergeThatNeverRunsFailsThePass(t *testing.T) {
	t.Parallel()
	w := scnWorld(t)
	w.scnDo(t, w.mergeDuringRecheck("a"))
	// A pass that ends with the merge still armed re-checked nothing: it must not report
	// success, and the next pass starts disarmed.
	if err := w.armedResult(); !errors.Is(err, scnErrArmedNotRun) {
		t.Fatalf("armedResult with an unfired merge = %v, want %v", err, scnErrArmedNotRun)
	}
	if err := w.armedResult(); err != nil {
		t.Fatalf("armedResult after disarming = %v, want nil", err)
	}
	if n := w.scnCount(t, "task-landed")["a"]; n != 0 {
		t.Errorf("task-landed events of a = %d, want 0: the armed merge never ran", n)
	}
}
