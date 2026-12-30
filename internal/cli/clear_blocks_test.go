package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// clearBlocksRepo is a goal repo (goalRepo) with g1 approved, a second goal g2 from the same
// plan, and a store scoped to the repository.
type clearBlocksRepo struct {
	root  string
	s     *store.Store
	cfg   config.Config
	paths project.Paths
}

func newClearBlocksRepo(t *testing.T) clearBlocksRepo {
	t.Helper()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, fanInPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	paths := project.PathsAt(root)
	cfg, err := loadConfig(Env{Stdout: &bytes.Buffer{}, Stderr: &bytes.Buffer{}}, paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(context.Background(), paths.DB, store.Options{Repo: store.Repo{Root: root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return clearBlocksRepo{root: root, s: s, cfg: cfg, paths: paths}
}

// clearBlocksBlock blocks task id with reason and records c as what clears it.
func (h clearBlocksRepo) clearBlocksBlock(t *testing.T, id, reason string, c store.BlockClear) {
	t.Helper()
	ctx := context.Background()
	if err := h.s.SetTaskStatus(ctx, id, store.TaskBlocked, store.PhaseGate, reason); err != nil {
		t.Fatal(err)
	}
	if err := h.s.SetBlockClear(ctx, id, c); err != nil {
		t.Fatal(err)
	}
}

// clearBlocksPass runs one clearBlocks pass with env and returns what it printed.
func (h clearBlocksRepo) clearBlocksPass(t *testing.T, env Env) string {
	t.Helper()
	var out bytes.Buffer
	env.Stdout, env.Stderr = &out, &out
	if err := clearBlocks(context.Background(), env, h.s, h.cfg, h.paths, "test", &out); err != nil {
		t.Fatalf("clearBlocks: %v\n%s", err, out.String())
	}
	return out.String()
}

func (h clearBlocksRepo) clearBlocksStatus(t *testing.T, id string) string {
	t.Helper()
	tk, err := h.s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

func clearBlocksReach(err *error) func(context.Context) error {
	return func(context.Context) error { return *err }
}

func TestClearBlocksRetriesAFlakyFirstGateOnceItsFixGoalLands(t *testing.T) {
	t.Parallel()
	h := newClearBlocksRepo(t)
	c := store.BlockClear{Kind: store.ClearGoalLands, Ref: "g2"}
	h.clearBlocksBlock(t, "g1/a", "gate failed on flaky test TestX; its fix is proposed as g2", c)
	if out := h.clearBlocksPass(t, Env{}); strings.Contains(out, "retried") {
		t.Fatalf("retried before g2 landed:\n%s", out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskBlocked {
		t.Fatalf("g1/a = %s before g2 landed, want blocked", st)
	}
	if err := h.s.SetGoalStatus(context.Background(), "g2", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	out := h.clearBlocksPass(t, Env{})
	if want := "g1/a: retried (clears when g2 lands)\n"; !strings.Contains(out, want) {
		t.Fatalf("pass output lacks %q:\n%s", want, out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a = %s after g2 landed, want pending", st)
	}
	if out := h.clearBlocksPass(t, Env{}); strings.Contains(out, "g1/a") {
		t.Errorf("a second pass touched g1/a again:\n%s", out)
	}
}

func TestClearBlocksRetriesAReachableBlockOnlyOnceTheProbeSucceeds(t *testing.T) {
	t.Parallel()
	h := newClearBlocksRepo(t)
	h.clearBlocksBlock(t, "g1/a", "unreachable: api.example", store.BlockClear{Kind: store.ClearReachable})
	reachErr := errors.New("dial api.example: no route")
	env := Env{Reach: clearBlocksReach(&reachErr)}
	out := h.clearBlocksPass(t, env)
	if !strings.Contains(out, "g1/a: stays blocked") || strings.Contains(out, "retried") {
		t.Fatalf("pass with the probe failing:\n%s", out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskBlocked {
		t.Fatalf("g1/a = %s while unreachable, want blocked", st)
	}
	reachErr = nil
	out = h.clearBlocksPass(t, env)
	if want := "g1/a: retried (clears when the API and origin are reachable)\n"; !strings.Contains(out, want) {
		t.Fatalf("pass output lacks %q:\n%s", want, out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a = %s once reachable, want pending", st)
	}
}

func TestClearBlocksRetriesAHostBlockOnlyOnceTheHostWorks(t *testing.T) {
	t.Parallel()
	h := newClearBlocksRepo(t)
	h.cfg.Host.Kind = "herdr"
	h.clearBlocksBlock(t, "g1/a", "host: herdr host: server unreachable", store.BlockClear{Kind: store.ClearHostWorks})
	lookPath, log := fakeHerdr(t)
	bin := filepath.Join(filepath.Dir(log), "herdr")
	env := Env{Getenv: fakeGetenv(map[string]string{"HERDR_ENV": "1", "HERDR_WORKSPACE_ID": "w8"}), LookPath: lookPath}
	// With its program gone, herdr does not answer.
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	out := h.clearBlocksPass(t, env)
	if !strings.Contains(out, "g1/a: stays blocked (clears when the host works again)") || strings.Contains(out, "retried") {
		t.Fatalf("pass with the host down:\n%s", out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskBlocked {
		t.Fatalf("g1/a = %s with the host down, want blocked", st)
	}
	testenv.WriteExecutable(t, bin, tuiHerdr)
	out = h.clearBlocksPass(t, env)
	if want := "g1/a: retried (clears when the host works again)\n"; !strings.Contains(out, want) {
		t.Fatalf("pass output lacks %q:\n%s", want, out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a = %s once the host works, want pending", st)
	}
}

func TestClearBlocksNeverRetriesAnOperatorBlock(t *testing.T) {
	t.Parallel()
	h := newClearBlocksRepo(t)
	h.clearBlocksBlock(t, "g1/a", "needs a decision", store.BlockClear{Kind: store.ClearOperator})
	// A legacy block with no condition recorded and nothing derivable waits too.
	if err := h.s.SetTaskStatus(context.Background(), "g1/b", store.TaskBlocked, store.PhaseGate, "gate failed"); err != nil {
		t.Fatal(err)
	}
	out := h.clearBlocksPass(t, Env{})
	if strings.Contains(out, "g1/a") || strings.Contains(out, "g1/b") {
		t.Fatalf("pass touched an operator block:\n%s", out)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		if st := h.clearBlocksStatus(t, id); st != store.TaskBlocked {
			t.Errorf("%s = %s, want blocked", id, st)
		}
	}
}

func TestClearBlocksPrintsAProbeErrorAndLeavesTheTaskBlocked(t *testing.T) {
	t.Parallel()
	h := newClearBlocksRepo(t)
	// The goal it waits for does not exist: the probe cannot decide.
	h.clearBlocksBlock(t, "g1/a", "waits for g99", store.BlockClear{Kind: store.ClearGoalLands, Ref: "g99"})
	out := h.clearBlocksPass(t, Env{})
	if !strings.Contains(out, "g1/a: stays blocked (clears when g99 lands): check whether goal g99 landed:") {
		t.Fatalf("pass output lacks the probe error naming g1/a:\n%s", out)
	}
	if st := h.clearBlocksStatus(t, "g1/a"); st != store.TaskBlocked {
		t.Fatalf("g1/a = %s after a probe error, want blocked", st)
	}
}

// TestClearBlocksRunPassesAHostCheck runs a task whose first implementer run fails on the
// host: with the run's HostCheck passing it goes back to pending at once, no attempt spent,
// and the goal ends done although max_attempts is 1.
func TestClearBlocksRunPassesAHostCheck(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {
  "g1/a": {"implementer": [{"error": "herdr host: server unreachable"},
                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `
}}`
	root := goalRepo(t, script, "")
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "goal g1: done") {
		t.Fatalf("run: %+v", r)
	}
}

func TestClearBlocksCIGreenProbeReadsLatestRecordedResult(t *testing.T) {
	h := newClearBlocksRepo(t)
	ctx := context.Background()
	p := &clearBlocksProbes{ctx: ctx, s: h.s}
	id := "g1/a"
	record := func(sha, state string) {
		t.Helper()
		data := map[string]any{"sha": sha, "state": state, "checks": []any{}, "mergeable": "unknown"}
		if _, err := h.s.AppendEvent(ctx, "ci-status", "g1", id, data); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := p.CIGreen(ctx, id, "s1"); err != nil || ok {
		t.Fatalf("no record: CIGreen = %v, %v; want false, nil", ok, err)
	}
	for _, tc := range []struct {
		sha, state string
		want       bool
	}{
		{"s1", "failure", false},
		{"s1", "pending", false},
		{"s2", "success", false},
		{"s1", "success", true},
	} {
		record(tc.sha, tc.state)
		if ok, err := p.CIGreen(ctx, id, "s1"); err != nil || ok != tc.want {
			t.Errorf("latest %s at %s: CIGreen(s1) = %v, %v; want %v, nil", tc.state, tc.sha, ok, err, tc.want)
		}
	}
}
