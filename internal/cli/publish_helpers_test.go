package cli

// Helpers that tests of make check share with the end-to-end files behind the e2e build tag.

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// chainScript is the fake script of the chain plan as g2: a writes a.txt (aBody), b writes b.txt.
func chainScript(aBody string) string {
	return `{"tasks": {
  "g2/a": ` + taskSteps(`{"a.txt": "`+aBody+`\n"}`) + `,
  "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `
}}`
}

// autoPublishRepo makes a repo with the config publishCfg (e.g. `publish = "auto"`) and the
// chain plan approved as g2 (b depends on a). With remote it adds a bare remote and returns it.
func autoPublishRepo(t *testing.T, publishCfg string, remote bool) (root, bare string) {
	t.Helper()
	root = goalRepo(t, chainScript("a"), publishCfg)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if remote {
		bare = addRemote(t, root)
	}
	return root, bare
}

// ramRepo makes a repo with publish = "auto", the given fake script and parallelism config
// lines, and a bare remote, with goal g1 approved: p, and c depending on p, its gate held on
// barrier g1-c. It returns the repo and the bare remote.
func ramRepo(t *testing.T, g *gates, script, parallel string) (root, bare string) {
	t.Helper()
	root = schedRepoCfg(t, script, parallel)
	path := filepath.Join(root, ".mill", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(data), `publish = "manual"`, "publish = \"auto\"\npublish_stacked = true", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and child",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", barrier: "g1-c", deps: []string{"p"}}))
	return root, addRemote(t, root)
}

// ramStart starts `mill run` (every goal) with watching enabled. Its merge checks run every
// millisecond until one finds g1/p landed; then the merge timer parks (parked is set) until
// the run ends, so only the auto-publish of the run's tasks can move g1/c afterwards.
func ramStart(t *testing.T, root string, g *gates, s *store.Store) (r *asyncRun, parked *atomic.Bool) {
	t.Helper()
	parked = &atomic.Bool{}
	r = rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		if st, _ := statusOf(t, s, "g1/p"); st == store.TaskLanded {
			parked.Store(true)
			<-ctx.Done()
			return false
		}
		return rwSleep(ctx)
	})
	return r, parked
}

// ramLandParent waits until the run holds g1/c in its gate with g1/p published, merges p on
// the forge (with conflict, after a commit to the forge's main that conflicts with c's
// c.txt), and waits until a merge check landed it and the merge timer parked.
func ramLandParent(t *testing.T, s *store.Store, r *asyncRun, f string, parked *atomic.Bool, conflict bool) (head string) {
	t.Helper()
	waitHeld(t, s, r, "g1/c")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	head, base := rmrHead(t, s, "g1/c")
	if base != "mill/g1/p" {
		t.Fatalf("g1/c is based on %q, want mill/g1/p", base)
	}
	if conflict {
		gitC(t, f, "pull", "-q", "--ff-only", "origin", "main")
		forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	}
	mergeReview(t, f, "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitSched(t, r, "the merge timer to park", parked.Load)
	return head
}

// rmrRepo makes a repo with publish = "manual", the given fake script and parallelism config
// lines, a bare remote, and goal g1: p, and c depending on p. g1 is run, then c is approved
// (queued: p is not published yet) and p approved (published), so c waits in the approval
// queue for p to land. It returns the repo and the bare remote.
func rmrRepo(t *testing.T, g *gates, script, parallel string) (root, bare string) {
	t.Helper()
	root = schedRepoCfg(t, script, parallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and child",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", deps: []string{"p"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare = addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g1/c"); r.code != ExitOK || !strings.Contains(r.stdout, "approved g1/c: queued") {
		t.Fatalf("approve g1/c: %+v", r)
	}
	if r := run(t, root, nil, "review", "approve", "g1/p"); r.code != ExitOK {
		t.Fatalf("approve g1/p: %+v", r)
	}
	s := openTestStore(t, root)
	if st, _ := statusOf(t, s, "g1/p"); st != store.TaskPublished {
		t.Fatalf("g1/p = %s, want published", st)
	}
	if c, err := s.GetTask(context.Background(), "g1/c"); err != nil || c.Status != store.TaskVerified || !c.Approved {
		t.Fatalf("g1/c = %+v (%v), want verified and approved (queued)", c, err)
	}
	return root, bare
}

// rmrStart starts `mill run` (every goal) with watching enabled, the given merge wait and
// millisecond keep waits. At cleanup every barrier is released, the run is cancelled and
// waited for.
func rmrStart(t *testing.T, root string, g *gates, mergeWait func(context.Context, time.Duration) bool) *asyncRun {
	t.Helper()
	return rmrStartArgs(t, root, g, mergeWait, "run")
}

// rmrStartArgs is rmrStart running `mill <args>`.
func rmrStartArgs(t *testing.T, root string, g *gates, mergeWait func(context.Context, time.Duration) bool, args ...string) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			KeepWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, MergeWait: mergeWait, RunWatch: true}, args)
	})
	t.Cleanup(func() {
		g.release(t, "all")
		cancel()
		r.finish(t)
	})
	return r
}

// rmrHead is task id's recorded branch head.
func rmrHead(t *testing.T, s *store.Store, id string) (head, base string) {
	t.Helper()
	b, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b.HeadSHA, b.Base
}

// rmrShell is a fake-runner shell step that logs "s" and "e" lines to log around waiting
// for barrier name in dir ("" waits for nothing).
func rmrShell(t *testing.T, log, dir, name string) string {
	t.Helper()
	sh := "echo s >> " + testenv.Quote(log) + "; "
	if name != "" {
		sh += "{ " + testenv.WaitForFileUntilGoneScript(dir, name, "all") + "; } || exit 1; "
	}
	sh += "echo e >> " + testenv.Quote(log)
	b, err := json.Marshal(sh)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// rmrMaxConcurrent replays log's "s"/"e" lines and returns the most agents running at once.
func rmrMaxConcurrent(t *testing.T, log string) (most, started int) {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	n := 0
	for _, l := range strings.Fields(string(b)) {
		if l == "s" {
			n++
			started++
		} else {
			n--
		}
		most = max(most, n)
	}
	return most, started
}

// chainPublished runs the chain plan as g2 (b depends on a), adds a bare remote and, when
// publish is set, publishes both tasks.
// publishStackedCfg sets publish_stacked = true in the repo's config: a child of a published,
// unlanded parent is published stacked on the parent's review instead of waiting for it to land.
func publishStackedCfg(t *testing.T, root string) {
	t.Helper()
	path := project.PathsAt(root).Config
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append([]byte("publish_stacked = true\n"), data...), 0o644); err != nil {
		t.Fatal(err)
	}
}

func chainPublished(t *testing.T, publish bool) (root, bare string) {
	t.Helper()
	// The tests approve tasks themselves; publish = auto has its own tests.
	root = goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "publish = \"manual\"\npublish_stacked = true\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	bare = addRemote(t, root)
	if publish {
		for _, id := range []string{"g2/a", "g2/b"} {
			if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
				t.Fatalf("approve %s: %+v", id, r)
			}
		}
	}
	return root, bare
}

// forge is a clone of the bare remote on main where tests play the forge's merge button.
// A run may be pushing to the remote meanwhile, so the clone goes through git's transport
// (--no-local): a local clone copies the remote's object files, among them the temporary ones
// of a push in progress, and fails when git removes one under it.
func forge(t *testing.T, bare string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "forge")
	gitC(t, t.TempDir(), "clone", "-q", "--no-local", bare, dir)
	gitC(t, dir, "checkout", "-q", "-B", "main", "origin/main")
	return dir
}

func TestForgeCloneLeavesTheFilesOfAPushInProgressBehind(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	gitC(t, root, "init", "-q", "-b", "main")
	gitC(t, root, "commit", "-q", "--allow-empty", "-m", "base")
	bare := addRemote(t, root)
	// What the receiving end of a push holds until it accepts or rejects the objects.
	incoming := filepath.Join("objects", "tmp_objdir-incoming-test")
	if err := os.MkdirAll(filepath.Join(bare, incoming), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bare, incoming, "bulk_fsync_test"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	f := forge(t, bare)

	if _, err := os.Stat(filepath.Join(f, ".git", incoming)); !os.IsNotExist(err) {
		t.Errorf("the forge clone holds the push's %s (stat: %v), want it left in the remote", incoming, err)
	}
}

func forgeCommit(t *testing.T, dir, name, body, msg string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, dir, "add", name)
	gitC(t, dir, "commit", "-q", "-m", msg)
}

func lastEvent(t *testing.T, s *store.Store, id, kind string) map[string]any {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == kind {
			var d map[string]any
			if err := json.Unmarshal(evs[i].Data, &d); err != nil {
				t.Fatal(err)
			}
			return d
		}
	}
	t.Fatalf("%s has no %s event", id, kind)
	return nil
}

// busyWorker is a running attempt on a task whose recorded worker is a live process.
type busyWorker struct {
	s       *store.Store
	attempt int64
	pid     int
	doing   string
	exited  chan struct{}
}

// startBusyAttempt records a running reviewer attempt on id whose worker pid is a live
// `sleep` process, as a `mill run` in another terminal would.
func startBusyAttempt(t *testing.T, root, id string) *busyWorker {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	n, err := s.MaxAttemptN(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	aid, err := s.StartAttempt(ctx, id, n+1, "reviewer")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w := &busyWorker{s: s, attempt: aid, pid: cmd.Process.Pid, exited: make(chan struct{})}
	go func() { cmd.Wait(); close(w.exited) }()
	t.Cleanup(func() { cmd.Process.Kill(); <-w.exited })
	if err := s.SetAttemptProcess(ctx, aid, w.pid, "claude", ""); err != nil {
		t.Fatal(err)
	}
	w.doing = "attempt " + strconv.Itoa(n+1) + " (reviewer) running"
	return w
}

// assertUntouched checks the attempt is still running with its pid and the worker is alive.
func (w *busyWorker) assertUntouched(t *testing.T) {
	t.Helper()
	select {
	case <-w.exited:
		t.Errorf("worker pid %d was killed", w.pid)
	default:
	}
	running, err := w.s.RunningAttempts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range running {
		if a.ID == w.attempt && a.PID == w.pid {
			return
		}
	}
	t.Errorf("attempt %d is no longer running with pid %d: %+v", w.attempt, w.pid, running)
}

func assertNoClaims(t *testing.T, root string) {
	t.Helper()
	claims, err := openTestStore(t, root).ClaimedTasks(context.Background())
	if err != nil || len(claims) != 0 {
		t.Errorf("claims left = %+v, %v", claims, err)
	}
}
