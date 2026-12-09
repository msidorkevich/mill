package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// envGate is a fake gate command whose program "is not on PATH" until it is fixed: it counts
// its runs, and exits 127 with `sh: gotool: command not found` (or, with mode "notfound1",
// exits 1 with that message) while no mode file says "pass" or "fail".
type envGate struct {
	dir string
	cmd string
}

func newEnvGate(t *testing.T, mode string) envGate {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "gate.sh")
	src := `d='` + dir + `'
n=$(cat "$d/count" 2>/dev/null || echo 0); echo $((n+1)) > "$d/count"
mode=$(cat "$d/mode" 2>/dev/null)
case "$mode" in
pass) exit 0;;
fail) echo "--- FAIL: TestReal (0.00s)"; echo "real failure in hello.txt"; exit 1;;
notfound1) echo "sh: gotool: command not found" >&2; exit 1;;
*) echo "sh: gotool: command not found" >&2; exit 127;;
esac
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	g := envGate{dir: dir, cmd: "sh " + script}
	if mode != "" {
		g.set(t, mode)
	}
	return g
}

func (g envGate) set(t *testing.T, mode string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(g.dir, "mode"), []byte(mode+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (g envGate) runs(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(g.dir, "count"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// envPathHead is the PATH head the gate of e sees: the first three entries of mill's PATH.
func envPathHead() string {
	var out []string
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if p != "" && len(out) < 3 {
			out = append(out, p)
		}
	}
	return strings.Join(out, ":")
}

// blockOnEnv runs task g1/a of a one-task goal with the gate g and checks it is blocked on
// the gate environment.
func blockOnEnv(t *testing.T, e *env, g envGate) {
	t.Helper()
	out := e.run(t, "g1/a")
	want := "the gate environment cannot run `" + g.cmd + "`: `gotool` is not on PATH (PATH seen by the gate: " +
		envPathHead() + "); fix the environment, then `mill run g1 --retry-blocked`"
	if out.Status != store.TaskBlocked || out.Reason != want {
		t.Fatalf("outcome = %+v\nwant reason %q\n%s", out, want, e.out)
	}
	task, err := e.p.Store.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != store.TaskBlocked || task.Phase != store.PhaseGate || task.Reason != want {
		t.Fatalf("task = %s (%s): %s", task.Status, task.Phase, task.Reason)
	}
}

func TestGateEnvMissingCommandBlocksWithoutBaseRunOrFinding(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"", "notfound1"} {
		t.Run("mode="+mode, func(t *testing.T) {
			t.Parallel()
			g := newEnvGate(t, mode)
			e := setup(t, g.cmd, runner.Script{
				runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("a.txt", "a again\n")},
				runner.RoleVerifier:    {verdict("pass")},
			}, checkBase)
			e.goal(t, nil)
			blockOnEnv(t, e, g)
			if n := g.runs(t); n != 1 {
				t.Errorf("the gate command ran %d times, want once (no re-run, no run on the starting point)", n)
			}
			if evs := e.events(t, "g1/a", "gate-base-failing"); len(evs) != 0 {
				t.Errorf("gate-base-failing events = %v, want none", evs)
			}
			evs := e.events(t, "g1/a", "gate-env-missing")
			if len(evs) != 1 || evs[0]["program"] != "gotool" || evs[0]["command"] != g.cmd || evs[0]["attempt"] != float64(1) {
				t.Errorf("gate-env-missing events = %v", evs)
			}
			if evs := e.events(t, "g1/a", "attempt-findings"); len(evs) != 0 {
				t.Errorf("attempt-findings = %v, want none", evs)
			}
			if n := len(prompts(e.fake, runner.RoleImplementer)); n != 1 {
				t.Errorf("implementer ran %d times, want once", n)
			}
			e.assertNoBaseWorktree(t, "g1/a")
		})
	}
}

func TestGateEnvMissingRetryRerunsGateAtHeadWithoutImplementer(t *testing.T) {
	t.Parallel()
	g := newEnvGate(t, "")
	e := setup(t, g.cmd, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, checkBase)
	e.goal(t, nil)
	blockOnEnv(t, e, g)
	head := e.branchHead(t, "g1/a")

	g.set(t, "pass")
	if err := e.p.Store.SetTaskStatus(context.Background(), "g1/a", store.TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskVerified || out.Attempts != 0 {
		t.Fatalf("outcome = %+v, want verified with no implementer attempt\n%s", out, e.out)
	}
	if n := len(prompts(e.fake, runner.RoleImplementer)); n != 1 {
		t.Errorf("implementer ran %d times, want once (none on the retry)", n)
	}
	if n := len(prompts(e.fake, runner.RoleVerifier)); n != 1 {
		t.Errorf("verifier ran %d times, want once", n)
	}
	if n := g.runs(t); n != 2 {
		t.Errorf("the gate command ran %d times, want twice", n)
	}
	gates := e.events(t, "g1/a", "task-gate")
	if len(gates) != 2 || gates[1]["head"] != head {
		t.Errorf("task-gate events = %v, want the retry's gate at the head %s", gates, head)
	}
}

func TestGateEnvMissingRetryWithRealFailureGoesThroughTriage(t *testing.T) {
	t.Parallel()
	g := newEnvGate(t, "")
	e := setup(t, g.cmd, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("a.txt", "fixed\n")},
		runner.RoleVerifier:    {verdict("pass")},
	}, nil)
	e.goal(t, nil)
	blockOnEnv(t, e, g)

	// The environment is fixed, but the change really fails until the next implementer's.
	g.set(t, "fail")
	if err := e.p.Store.SetTaskStatus(context.Background(), "g1/a", store.TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	e.p.Runner = passOnImplement{Runner: e.fake, g: g, t: t}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified after one new implementer attempt\n%s", out, e.out)
	}
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 2 {
		t.Fatalf("implementer ran %d times, want twice", len(ps))
	}
	if !strings.Contains(ps[1], "real failure in hello.txt") {
		t.Errorf("the retry's implementer prompt lacks the gate finding:\n%s", ps[1])
	}
	if strings.Contains(ps[1], "not on PATH") || strings.Contains(ps[1], "command not found") || e.findingsMention(t, "g1/a", "command not found") {
		t.Errorf("a finding of the environment block reached the next attempt:\n%s", ps[1])
	}
	if n := g.runs(t); n != 4 {
		t.Errorf("the gate command ran %d times, want 4 (block, retry gate, its re-run, the new attempt)", n)
	}
}

// passOnImplement makes the gate pass once an implementer runs.
type passOnImplement struct {
	runner.Runner
	g envGate
	t *testing.T
}

func (r passOnImplement) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer {
		r.g.set(r.t, "pass")
	}
	return r.Runner.Run(ctx, req)
}

func (e *env) branchHead(t *testing.T, id string) string {
	t.Helper()
	br, err := e.p.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br.HeadSHA
}
