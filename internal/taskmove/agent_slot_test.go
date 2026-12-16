package taskmove

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

type tmsEnv struct {
	s     *store.Store
	cfg   config.Config
	paths project.Paths
	root  string
	wt    string
	fake  *runner.Fake
	rv    *Resolver
	// onClock, when set, runs each time the store reads its clock.
	onClock func()
}

func tmsWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tmsCommit(t *testing.T, dir, name, content string) string {
	t.Helper()
	tmsWrite(t, filepath.Join(dir, name), content)
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", "change "+name)
	return git(t, dir, "rev-parse", "HEAD")
}

// tmsSetup creates a repository and a store with an approved goal of the given tasks.
func tmsSetup(t *testing.T, script runner.Script, tasks []taskspec.Spec) *tmsEnv {
	t.Helper()
	ctx := context.Background()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "config", "user.name", "t")
	git(t, root, "config", "user.email", "t@example.com")
	git(t, root, "config", "commit.gpgsign", "false")
	tmsWrite(t, filepath.Join(root, ".gitignore"), ".mill/\n")
	git(t, root, "add", ".gitignore")
	tmsCommit(t, root, "shared.txt", "original\n")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	e := &tmsEnv{paths: paths, root: root}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time {
		if e.onClock != nil {
			e.onClock()
		}
		return time.Unix(0, 0)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "tms", Tasks: tasks}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "tms", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.BaseBranch = "main"
	cfg.Remote = ""
	cfg.CheckCmd = "true"
	cfg.GateMaxLoad = new(float64) // 0: the gate never waits for the load of the test machine
	cfg.WorktreeRoot = t.TempDir()
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	cfg.Budget.Task = budget.Limits{}
	cfg.Budget.Goal = budget.Limits{}
	e.s, e.cfg, e.fake = s, cfg, runner.NewFake(script)
	out := &bytes.Buffer{}
	p := &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: s, Runner: e.fake, Host: host.NewExec(), Cfg: cfg, Paths: paths, Home: t.TempDir(), Out: out}
	e.rv = &Resolver{Pipeline: p, Out: out, Who: "test"}
	return e
}

func tmsSpec(id string, deps ...string) taskspec.Spec {
	return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "change " + id,
		Acceptance: []string{id + " is changed"}, Owns: []string{}, Size: "S", DependsOn: deps}
}

// tmsBranch gives task id a branch off main with one commit writing content to name, makes it
// verified and returns its worktree.
func (e *tmsEnv) tmsBranch(t *testing.T, id, name, content string) string {
	t.Helper()
	ctx := context.Background()
	base := git(t, e.root, "rev-parse", "main")
	wt := filepath.Join(t.TempDir(), "wt")
	git(t, e.root, "worktree", "add", "-q", "-b", "mill/"+id, wt, base)
	head := tmsCommit(t, wt, name, content)
	if err := e.s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main",
		BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	attempt, err := e.s.StartAttempt(ctx, id, 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinishAttempt(ctx, attempt, "ok", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.s, id, store.TaskVerified)
	return wt
}

// tmsLinear is a task whose base branch advanced, in mainFile, after it changed shared.txt.
func tmsLinear(t *testing.T, mainFile string) (*tmsEnv, string) {
	t.Helper()
	e := tmsSetup(t, runner.Script{
		runner.RoleResolver: {{Output: json.RawMessage(`{"summary":"kept both sides","resolved":["shared.txt"]}`),
			Files: map[string]string{"shared.txt": "both\n"}}},
		runner.RoleVerifier: {{Output: json.RawMessage(`{"verdict":"pass","summary":"checked","findings":[]}`)}},
	}, []taskspec.Spec{tmsSpec("a")})
	const id = "g1/a"
	e.wt = e.tmsBranch(t, id, "shared.txt", "task\n")
	tmsCommit(t, e.root, mainFile, "main\n")
	return e, id
}

func (e *tmsEnv) tmsMove(t *testing.T, id string) (Result, error) {
	t.Helper()
	ctx := context.Background()
	task, err := e.s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	return Move(ctx, e.s, e.cfg, e.paths, task, e.rv)
}

func TestMoveAgentSlotIsNotAskedForWithoutConflict(t *testing.T) {
	t.Parallel()
	e, id := tmsLinear(t, "other.txt")
	asked := 0
	e.rv.TryAgent = func(string) (func(), bool) {
		asked++
		return nil, false
	}
	mr, err := e.tmsMove(t, id)
	if err != nil {
		t.Fatal(err)
	}
	if asked != 0 || len(e.fake.Calls()) != 0 {
		t.Errorf("asked %d times, runner calls %d; want none", asked, len(e.fake.Calls()))
	}
	if head := git(t, e.wt, "rev-parse", "HEAD"); mr.NewHead != head || mr.NewHead == mr.OldHead {
		t.Errorf("result = %+v, want a move to %s", mr, head)
	}
}

func TestMoveAgentSlotResolvesConflictAndReleasesOnce(t *testing.T) {
	t.Parallel()
	e, id := tmsLinear(t, "shared.txt")
	released, callsAtRelease := 0, 0
	e.rv.TryAgent = func(task string) (func(), bool) {
		if task != id {
			t.Errorf("slot asked for %s, want %s", task, id)
		}
		return func() {
			released++
			callsAtRelease = len(e.fake.Calls())
		}, true
	}
	mr, err := e.tmsMove(t, id)
	if err != nil {
		t.Fatal(err)
	}
	if !mr.Resolved {
		t.Errorf("result = %+v, want resolved", mr)
	}
	if released != 1 || callsAtRelease != 2 {
		t.Errorf("released %d times after %d runner calls; want once, after resolver and verifier", released, callsAtRelease)
	}
}

func TestMoveAgentSlotMissingLeavesTaskUnchanged(t *testing.T) {
	t.Parallel()
	e, id := tmsLinear(t, "shared.txt")
	ctx := context.Background()
	if err := e.s.ApproveTask(ctx, id, 1); err != nil {
		t.Fatal(err)
	}
	beforeTask, err := e.s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	beforeBranch, err := e.s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	e.rv.TryAgent = func(string) (func(), bool) { return nil, false }

	if _, err = e.tmsMove(t, id); !errors.Is(err, ErrNoAgentSlot) {
		t.Fatalf("Move = %v, want ErrNoAgentSlot", err)
	}
	after, err := e.s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != beforeTask.Status || after.Reason != beforeTask.Reason || !beforeTask.Approved || !after.Approved {
		t.Errorf("task = %+v, want unchanged %+v", after, beforeTask)
	}
	br, err := e.s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA != beforeBranch.HeadSHA || br.BaseSHA != beforeBranch.BaseSHA || br.StartSHA != beforeBranch.StartSHA || br.GateSHA != beforeBranch.GateSHA {
		t.Errorf("branch row = %+v, want unchanged %+v", br, beforeBranch)
	}
	if head := git(t, e.wt, "rev-parse", "HEAD"); head != beforeBranch.HeadSHA {
		t.Errorf("head = %s, want %s", head, beforeBranch.HeadSHA)
	}
	if st := git(t, e.wt, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %q", st)
	}
	if len(e.fake.Calls()) != 0 {
		t.Errorf("runner calls = %+v, want none", e.fake.Calls())
	}
}
