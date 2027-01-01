package pipeline_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

type restackDepsEnv struct {
	p    *pipeline.Pipeline
	s    *store.Store
	fake *runner.Fake
	out  *mergeCheckBuf
	root string
	goal string
}

// restackDepsSetup creates a temporary repo, a goal whose tasks depend on each other per deps
// (local ids, in plan order) and a pipeline on the fake runner playing scripts (by local id),
// with a fixed clock and millisecond polls.
func restackDepsSetup(t *testing.T, order []string, deps map[string][]string, scripts map[string]runner.Script) *restackDepsEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root := pipeline.PipelineTmplReadme.Copy(t)
	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "goal", Assumptions: []string{}}
	for _, id := range order {
		d := deps[id]
		if d == nil {
			d = []string{}
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do " + id,
			Acceptance: []string{"works"}, Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: d})
	}
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	tasks := map[string]runner.Script{}
	for id, sc := range scripts {
		tasks[store.TaskID(g.ID, id)] = sc
	}
	cfg := config.Default()
	cfg.CheckCmd = "true"
	cfg.GateCheckBase = false
	cfg.OwnsPolicy = "off"
	cfg.WorktreeRoot = t.TempDir()
	cfg.GateTimeout = config.Duration{Duration: testenv.HangLimit(t)} // the gates must pass, however slow the machine
	cfg.Runner.Kind = "fake"
	cfg.Runner.FakeScript = "unused"
	cfg.Budget.Task = budget.Limits{}
	cfg.GateMaxLoad = new(float64) // gate_max_load 0: the gates never wait on the real machine's load
	fake := runner.NewFake(runner.FakeScript{Tasks: tasks})
	out := &mergeCheckBuf{}
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	p := &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: s, Runner: fake, Host: host.NewExec(), Cfg: cfg, Paths: paths, Home: t.TempDir(),
		Out: out, Now: func() time.Time { return clock }, GateSlotPoll: time.Millisecond, ReapPoll: time.Millisecond}
	pipeline.PipelineGateExecutor(t, p)
	return &restackDepsEnv{p: p, s: s, fake: fake, out: out, root: root, goal: g.ID}
}

func (e *restackDepsEnv) id(short string) string { return store.TaskID(e.goal, short) }

func (e *restackDepsEnv) run(t *testing.T, short string) pipeline.Outcome {
	t.Helper()
	out, err := e.p.Run(context.Background(), e.id(short))
	if err != nil {
		t.Fatalf("Run %s: %v\nlog:\n%s", short, err, e.out)
	}
	if out.Status != store.TaskVerified {
		t.Fatalf("Run %s = %+v, want verified\nlog:\n%s", short, out, e.out)
	}
	return out
}

// sendBack records what `mill review changes` does to a verified task.
func (e *restackDepsEnv) sendBack(t *testing.T, short string) {
	t.Helper()
	ctx := context.Background()
	n, err := e.s.MaxAttemptN(ctx, e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.RequestChanges(ctx, e.id(short), n, []prompt.Finding{{Source: "operator", Issue: "redo it"}}, "changes requested"); err != nil {
		t.Fatal(err)
	}
}

func (e *restackDepsEnv) branch(t *testing.T, short string) store.Branch {
	t.Helper()
	br, err := e.s.GetBranch(context.Background(), e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// calls counts the fake runner's calls for task short in role.
func (e *restackDepsEnv) calls(short string, role runner.Role) int {
	n := 0
	for _, c := range e.fake.Calls() {
		if c.TaskID == e.id(short) && c.Role == role {
			n++
		}
	}
	return n
}

func (e *restackDepsEnv) restackEvents(t *testing.T, short string) []map[string]string {
	t.Helper()
	evs, err := e.s.TaskEvents(context.Background(), e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, ev := range evs {
		if ev.Kind != pipeline.RestackedDependentEvent {
			continue
		}
		var d map[string]string
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func (e *restackDepsEnv) ancestor(t *testing.T, a, b string) bool {
	t.Helper()
	in, err := gitx.IsAncestor(context.Background(), e.root, a, b)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// show returns file at commit rev.
func (e *restackDepsEnv) show(t *testing.T, rev, file string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), e.root, "show", rev+":"+file)
	if err != nil {
		t.Fatalf("git show %s:%s: %v", rev, file, err)
	}
	return out
}

func restackDepsTask(attempts ...map[string]string) runner.Script {
	sc := runner.Script{}
	for _, files := range attempts {
		sc[runner.RoleImplementer] = append(sc[runner.RoleImplementer], mcImpl(files))
		sc[runner.RoleVerifier] = append(sc[runner.RoleVerifier], mcPass())
	}
	return sc
}

func restackDepsAssertRestacked(t *testing.T, e *restackDepsEnv, short, parent, newHead string, own map[string]string) store.Branch {
	t.Helper()
	br := e.branch(t, short)
	if !e.ancestor(t, newHead, br.HeadSHA) {
		t.Fatalf("%s head %s does not contain %s's new head %s\nlog:\n%s", short, br.HeadSHA, parent, newHead, e.out)
	}
	head, err := gitx.RevParse(context.Background(), br.Worktree, "HEAD")
	if err != nil || head != br.HeadSHA {
		t.Fatalf("%s worktree HEAD = %s, %v; want the recorded head %s", short, head, err, br.HeadSHA)
	}
	for f, want := range own {
		if got := e.show(t, br.HeadSHA, f); got != strings.TrimSuffix(want, "\n") && got != want {
			t.Errorf("%s:%s = %q, want %q", short, f, got, want)
		}
	}
	evs := e.restackEvents(t, short)
	if len(evs) != 1 || evs[0]["new_head"] != br.HeadSHA || evs[0]["after_verified"] != e.id(parent) || evs[0]["new_start"] != br.StartSHA {
		t.Errorf("%s restack events = %v, want one to %s", short, evs, br.HeadSHA)
	}
	if want := e.id(short) + " restacked onto " + e.id(parent); !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
	if tk, err := e.s.GetTask(context.Background(), e.id(short)); err != nil || tk.Status != store.TaskVerified {
		t.Errorf("%s = %+v, %v; want still verified", short, tk.Status, err)
	}
	return br
}

func TestRestackDepsMovesVerifiedChildAndFanInOntoSentBackParentsNewHead(t *testing.T) {
	t.Parallel()
	e := restackDepsSetup(t, []string{"a", "x", "b", "c", "f"},
		map[string][]string{"b": {"a"}, "c": {"b"}, "f": {"x", "a"}},
		map[string]runner.Script{
			"a": restackDepsTask(map[string]string{"a.txt": "a1\n"}, map[string]string{"a.txt": "a2\n"}),
			"x": restackDepsTask(map[string]string{"x.txt": "x\n"}),
			"b": restackDepsTask(map[string]string{"b.txt": "b\n"}),
			"c": restackDepsTask(map[string]string{"c.txt": "c\n"}),
			"f": restackDepsTask(map[string]string{"f.txt": "f\n"}),
		})
	oldA := e.run(t, "a").HeadSHA
	e.run(t, "x")
	e.run(t, "b")
	e.run(t, "c")
	e.run(t, "f")
	if !e.ancestor(t, oldA, e.branch(t, "b").HeadSHA) || !e.ancestor(t, oldA, e.branch(t, "f").HeadSHA) {
		t.Fatalf("b and f are not based on a's head\nlog:\n%s", e.out)
	}
	before := len(e.fake.Calls())

	e.sendBack(t, "a")
	newA := e.run(t, "a").HeadSHA
	if newA == oldA {
		t.Fatalf("a's head did not move")
	}

	b := restackDepsAssertRestacked(t, e, "b", "a", newA, map[string]string{"b.txt": "b\n", "a.txt": "a2\n"})
	if b.Base != pipeline.BranchName(e.id("a")) || b.BaseSHA != newA {
		t.Errorf("b base = %s %s, want a's branch at %s", b.Base, b.BaseSHA, newA)
	}
	// c is stacked on b, so it follows b onto a's new head.
	c := restackDepsAssertRestacked(t, e, "c", "a", newA, map[string]string{"c.txt": "c\n", "b.txt": "b\n"})
	if c.BaseSHA != b.HeadSHA {
		t.Errorf("c base = %s, want b's new head %s", c.BaseSHA, b.HeadSHA)
	}
	restackDepsAssertRestacked(t, e, "f", "a", newA, map[string]string{"f.txt": "f\n", "x.txt": "x\n", "a.txt": "a2\n"})

	// Only a's two agents ran after the send-back: none of the dependents'.
	if got := len(e.fake.Calls()) - before; got != 2 {
		t.Errorf("%d agent calls after the send-back, want 2 (a's implementer and verifier)", got)
	}
	for _, d := range []string{"b", "c", "f"} {
		if e.calls(d, runner.RoleImplementer) != 1 || e.calls(d, runner.RoleVerifier) != 1 || e.calls(d, runner.RoleResolver) != 0 {
			t.Errorf("%s agent calls: implementer %d, verifier %d, resolver %d; want 1, 1, 0", d,
				e.calls(d, runner.RoleImplementer), e.calls(d, runner.RoleVerifier), e.calls(d, runner.RoleResolver))
		}
	}
	// c is restacked after b, its dependency.
	log := e.out.String()
	if bi, ci := strings.Index(log, e.id("b")+" restacked"), strings.Index(log, e.id("c")+" restacked"); bi < 0 || ci < bi {
		t.Errorf("b must be restacked before c:\n%s", log)
	}
}

func TestRestackDepsConflictingChildGoesToResolver(t *testing.T) {
	t.Parallel()
	e := restackDepsCheckSetup(t, mcPass())
	e.run(t, "a")
	e.run(t, "b")
	e.sendBack(t, "a")
	newA := e.run(t, "a").HeadSHA

	restackDepsAssertRestacked(t, e, "b", "a", newA, map[string]string{"shared.txt": "a2 and b\n"})
	// The resolution is verified again: b's verifier runs twice.
	if e.calls("b", runner.RoleResolver) != 1 || e.calls("b", runner.RoleImplementer) != 1 || e.calls("b", runner.RoleVerifier) != 2 {
		t.Errorf("b agent calls: resolver %d, implementer %d, verifier %d; want 1, 1, 2",
			e.calls("b", runner.RoleResolver), e.calls("b", runner.RoleImplementer), e.calls("b", runner.RoleVerifier))
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 1 || evs[0]["resolved_by"] != "agent" {
		t.Errorf("b restack events = %v, want resolved_by agent", evs)
	}
}

func TestRestackDepsUnresolvedConflictLeavesChildUntouched(t *testing.T) {
	t.Parallel()
	b := restackDepsTask(map[string]string{"shared.txt": "b\n"})
	// The resolver answers but edits nothing: the conflict markers stay.
	b[runner.RoleResolver] = []runner.Step{{Output: json.RawMessage(`{"summary":"gave up","resolved":[]}`)}}
	e := restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"shared.txt": "a1\n"}, map[string]string{"shared.txt": "a2\n"}),
		"b": b,
	})
	e.run(t, "a")
	e.run(t, "b")
	oldB := e.branch(t, "b")
	e.sendBack(t, "a")
	out := e.run(t, "a")

	if out.Status != store.TaskVerified {
		t.Errorf("a = %s, want verified despite b's failed restack", out.Status)
	}
	if e.calls("b", runner.RoleResolver) != 1 {
		t.Errorf("b resolver calls = %d, want 1", e.calls("b", runner.RoleResolver))
	}
	if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA || got.StartSHA != oldB.StartSHA || got.BaseSHA != oldB.BaseSHA {
		t.Errorf("b branch = %+v, want unchanged %+v", got, oldB)
	}
	head, err := gitx.RevParse(context.Background(), oldB.Worktree, "HEAD")
	if err != nil || head != oldB.HeadSHA {
		t.Errorf("b worktree HEAD = %s, %v; want %s", head, err, oldB.HeadSHA)
	}
	if dirty, err := gitx.HasChanges(context.Background(), oldB.Worktree); err != nil || dirty {
		t.Errorf("b worktree dirty = %v, %v; want clean", dirty, err)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none", evs)
	}
	if tk, _ := e.s.GetTask(context.Background(), e.id("b")); tk.Status != store.TaskVerified {
		t.Errorf("b = %s, want still verified", tk.Status)
	}
	if want := e.id("b") + ": not restacked onto " + e.id("a") + " after it was verified again: "; !strings.Contains(e.out.String(), want) ||
		!strings.Contains(e.out.String(), "conflict markers are left") {
		t.Errorf("log lacks the reason %q:\n%s", want, e.out)
	}
}

func TestRestackDepsLeavesUnverifiedChildAlone(t *testing.T) {
	t.Parallel()
	e := restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"a.txt": "a1\n"}, map[string]string{"a.txt": "a2\n"}),
		"b": restackDepsTask(map[string]string{"b.txt": "b\n"}),
	})
	e.run(t, "a")
	e.run(t, "b")
	ctx := context.Background()
	if err := e.s.SetTaskStatus(ctx, e.id("b"), store.TaskBlocked, "", "held by the operator"); err != nil {
		t.Fatal(err)
	}
	oldB := e.branch(t, "b")
	e.sendBack(t, "a")
	e.run(t, "a")

	if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA || got.StartSHA != oldB.StartSHA {
		t.Errorf("b branch = %+v, want unchanged %+v", got, oldB)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none", evs)
	}
	if strings.Contains(e.out.String(), e.id("b")+" restacked") {
		t.Errorf("b was restacked:\n%s", e.out)
	}
}

func TestRestackDepsIgnoresParentNeverSentBack(t *testing.T) {
	t.Parallel()
	e := restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"a.txt": "a1\n"}, map[string]string{"a.txt": "a2\n"}),
		"b": restackDepsTask(map[string]string{"b.txt": "b\n"}),
	})
	e.run(t, "a")
	e.run(t, "b")
	oldB := e.branch(t, "b")
	// A retry that is not `mill review changes`.
	if err := e.s.SetTaskStatus(context.Background(), e.id("a"), store.TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	e.run(t, "a")

	if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA {
		t.Errorf("b head = %s, want unchanged %s", got.HeadSHA, oldB.HeadSHA)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none", evs)
	}
}

func TestRestackDepsFollowsSendBackThroughBlockedRunAndRetry(t *testing.T) {
	t.Parallel()
	e := restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"a.txt": "a1\n"}, map[string]string{"a.txt": "a2\n"}),
		"b": restackDepsTask(map[string]string{"b.txt": "b\n"}),
	})
	oldA := e.run(t, "a").HeadSHA
	e.run(t, "b")
	ctx := context.Background()

	e.sendBack(t, "a")
	// The run the send-back started blocks (clearing the sent-back mark), then a retry runs it.
	if err := e.s.SetTaskStatus(ctx, e.id("a"), store.TaskBlocked, "implement", "usage limit"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SetTaskStatus(ctx, e.id("a"), store.TaskPending, "", "retry"); err != nil {
		t.Fatal(err)
	}
	if tk, err := e.s.GetTask(ctx, e.id("a")); err != nil || tk.SentBack {
		t.Fatalf("a = %+v, %v; want no longer marked sent back after the block", tk, err)
	}
	newA := e.run(t, "a").HeadSHA
	if newA == oldA {
		t.Fatalf("a's head did not move")
	}

	restackDepsAssertRestacked(t, e, "b", "a", newA, map[string]string{"b.txt": "b\n", "a.txt": "a2\n"})
}

func TestRestackDepsIgnoresParentSentBackByMergeCheck(t *testing.T) {
	t.Parallel()
	e := restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"a.txt": "a1\n"}, map[string]string{"a.txt": "a2\n"}),
		"b": restackDepsTask(map[string]string{"b.txt": "b\n"}),
	})
	e.run(t, "a")
	e.run(t, "b")
	oldB := e.branch(t, "b")
	ctx := context.Background()
	n, err := e.s.MaxAttemptN(ctx, e.id("a"))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.CheckRequestChanges(ctx, e.id("a"), n, []prompt.Finding{{Source: "merge-check", Issue: "conflicts"}}, "merge check failed"); err != nil {
		t.Fatal(err)
	}
	e.run(t, "a")

	if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA {
		t.Errorf("b head = %s, want unchanged %s", got.HeadSHA, oldB.HeadSHA)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none", evs)
	}
}

// restackDepsCheckSetup sets up a and b (depending on a) both writing shared.txt, so that b's
// restack onto a's new head conflicts and the resolver keeps both; verify is b's verifier
// step after the resolution.
func restackDepsCheckSetup(t *testing.T, verify runner.Step) *restackDepsEnv {
	t.Helper()
	b := restackDepsTask(map[string]string{"shared.txt": "b\n"})
	b[runner.RoleVerifier] = append(b[runner.RoleVerifier], verify)
	b[runner.RoleResolver] = []runner.Step{{Output: json.RawMessage(`{"summary":"kept both","resolved":["shared.txt"]}`),
		Files: map[string]string{"shared.txt": "a2 and b\n"}}}
	return restackDepsSetup(t, []string{"a", "b"}, map[string][]string{"b": {"a"}}, map[string]runner.Script{
		"a": restackDepsTask(map[string]string{"shared.txt": "a1\n"}, map[string]string{"shared.txt": "a2\n"}),
		"b": b,
	})
}

// restackDepsCheckGates returns the heads of b's task-gate events of the restack phase.
func restackDepsCheckGates(t *testing.T, e *restackDepsEnv, short string) []string {
	t.Helper()
	evs, err := e.s.TaskEvents(context.Background(), e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	var heads []string
	for _, ev := range evs {
		if ev.Kind != "task-gate" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d[pipeline.RestackGatePhase] == true {
			head, _ := d["head"].(string)
			heads = append(heads, head)
		}
	}
	return heads
}

// restackDepsCheckVerifies counts b's verifier attempts started to check a resolution.
func restackDepsCheckVerifies(t *testing.T, e *restackDepsEnv, short string) int {
	t.Helper()
	as, err := e.s.Attempts(context.Background(), e.id(short))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range as {
		if a.Role == string(runner.RoleVerifier) && a.Origin == store.OriginResolve {
			n++
		}
	}
	return n
}

func TestRestackDepsResolvedChildIsReGatedAndReVerified(t *testing.T) {
	t.Parallel()
	e := restackDepsCheckSetup(t, mcPass())
	e.run(t, "a")
	e.run(t, "b")
	e.sendBack(t, "a")
	newA := e.run(t, "a").HeadSHA

	b := restackDepsAssertRestacked(t, e, "b", "a", newA, map[string]string{"shared.txt": "a2 and b\n"})
	if heads := restackDepsCheckGates(t, e, "b"); len(heads) != 1 || heads[0] != b.HeadSHA {
		t.Errorf("b restack gates at %v, want one at its new head %s\nlog:\n%s", heads, b.HeadSHA, e.out)
	}
	if n := restackDepsCheckVerifies(t, e, "b"); n != 1 {
		t.Errorf("b verifier attempts of origin %s = %d, want 1\nlog:\n%s", store.OriginResolve, n, e.out)
	}
	if b.GateSHA != b.HeadSHA {
		t.Errorf("b gate_sha = %s, want its new head %s", b.GateSHA, b.HeadSHA)
	}
}

func TestRestackDepsResolvedChildBlockedWhenVerifierFails(t *testing.T) {
	t.Parallel()
	fail := runner.Step{Output: json.RawMessage(`{"verdict":"fail","summary":"the merge dropped a2","findings":[{"file":"shared.txt","issue":"a2 is lost"}]}`)}
	e := restackDepsCheckSetup(t, fail)
	e.run(t, "a")
	e.run(t, "b")
	oldB := e.branch(t, "b")
	e.sendBack(t, "a")
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Errorf("a = %s, want verified despite b's failed restack", out.Status)
	}

	if n := restackDepsCheckVerifies(t, e, "b"); n != 1 {
		t.Errorf("b verifier attempts of origin %s = %d, want 1\nlog:\n%s", store.OriginResolve, n, e.out)
	}
	got := e.branch(t, "b")
	if got.HeadSHA != oldB.HeadSHA || got.StartSHA != oldB.StartSHA || got.BaseSHA != oldB.BaseSHA || got.Base != oldB.Base {
		t.Errorf("b branch = %+v, want back at %+v", got, oldB)
	}
	head, err := gitx.RevParse(context.Background(), oldB.Worktree, "HEAD")
	if err != nil || head != oldB.HeadSHA {
		t.Errorf("b worktree HEAD = %s, %v; want its old head %s", head, err, oldB.HeadSHA)
	}
	if dirty, err := gitx.HasChanges(context.Background(), oldB.Worktree); err != nil || dirty {
		t.Errorf("b worktree dirty = %v, %v; want clean", dirty, err)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none", evs)
	}
	tk, err := e.s.GetTask(context.Background(), e.id("b"))
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskVerified {
		t.Errorf("b = %s (restack blocked from %q), want blocked as a restack block from verified", tk.Status, tk.RestackBlockedFrom)
	}
	for _, want := range []string{"restacking onto " + e.id("a"), "failed at the verifier", "verdict fail: the merge dropped a2", "the branch is unchanged", "mill run --retry-blocked"} {
		if !strings.Contains(tk.Reason, want) {
			t.Errorf("b reason %q lacks %q", tk.Reason, want)
		}
	}
	if want := e.id("b") + ": not restacked onto " + e.id("a") + " after it was verified again: it is blocked: "; !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
}

func TestRestackDepsBudgetBlockRecordsClearKind(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		limit  func(c *config.Config, l budget.Limits)
		ref    func(e *restackDepsEnv) string
		reason string
	}{
		{"task budget", func(c *config.Config, l budget.Limits) { c.Budget.Task = l },
			func(e *restackDepsEnv) string { return e.id("b") }, "task budget cannot cover the verifier"},
		{"goal budget", func(c *config.Config, l budget.Limits) { c.Budget.Goal = l },
			func(e *restackDepsEnv) string { return e.goal }, "goal budget exhausted for "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := restackDepsCheckSetup(t, mcPass())
			e.p.Cfg.Budget.Attempt = budget.Limits{USD: 0.5}
			e.p.Cfg.Budget.Size = nil
			e.p.Cfg.Budget.VerifierShare = 0.5
			e.p.Cfg.Budget.Goal = budget.Limits{}
			e.run(t, "a")
			e.run(t, "b")
			oldB := e.branch(t, "b")
			e.sendBack(t, "a")
			// The gate runs after the resolver and before the verifier: the budget, which
			// covered every agent so far, covers no verifier from then on.
			restackGate := e.p.RestackGate
			e.p.RestackGate = func(ctx context.Context, p *pipeline.Pipeline, tk store.Task, br store.Branch, phase string) (gate.Result, error) {
				tc.limit(&p.Cfg, budget.Limits{USD: 0.1})
				return restackGate(ctx, p, tk, br, phase)
			}
			e.run(t, "a")

			if n := restackDepsCheckVerifies(t, e, "b"); n != 0 {
				t.Errorf("b verifier attempts of origin %s = %d, want 0", store.OriginResolve, n)
			}
			if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA {
				t.Errorf("b head = %s, want back at %s", got.HeadSHA, oldB.HeadSHA)
			}
			tk, err := e.s.GetTask(context.Background(), e.id("b"))
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskVerified || !strings.Contains(tk.Reason, tc.reason) {
				t.Errorf("b = %s (restack blocked from %q, %q), want a restack block from verified by the %s\nlog:\n%s", tk.Status, tk.RestackBlockedFrom, tk.Reason, tc.name, e.out)
			}
			want := store.BlockClear{Kind: store.ClearBudget, Ref: tc.ref(e)}
			if tk.BlockClear == nil || *tk.BlockClear != want {
				t.Errorf("b clear = %+v, want %+v\nlog:\n%s", tk.BlockClear, want, e.out)
			}
		})
	}
}

func TestRestackDepsResolvedChildFailsClosedWithoutRestackGate(t *testing.T) {
	t.Parallel()
	e := restackDepsCheckSetup(t, mcPass())
	e.p.RestackGate = nil
	e.run(t, "a")
	e.run(t, "b")
	oldB := e.branch(t, "b")
	e.sendBack(t, "a")
	if out := e.run(t, "a"); out.Status != store.TaskVerified {
		t.Errorf("a = %s, want verified despite b's unchecked restack", out.Status)
	}

	if heads := restackDepsCheckGates(t, e, "b"); len(heads) != 0 {
		t.Errorf("b restack gates at %v, want none without a restack gate", heads)
	}
	if n := restackDepsCheckVerifies(t, e, "b"); n != 0 {
		t.Errorf("b verifier attempts of origin %s = %d, want 0", store.OriginResolve, n)
	}
	if evs := e.restackEvents(t, "b"); len(evs) != 0 {
		t.Errorf("b restack events = %v, want none: the resolution was not checked", evs)
	}
	if got := e.branch(t, "b"); got.HeadSHA != oldB.HeadSHA || got.GateSHA != oldB.GateSHA {
		t.Errorf("b branch = %+v, want back at %+v", got, oldB)
	}
	tk, err := e.s.GetTask(context.Background(), e.id("b"))
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "no gate is set up to check the resolution") {
		t.Errorf("b = %s (%q), want blocked because no gate checks the resolution\nlog:\n%s", tk.Status, tk.Reason, e.out)
	}
}
