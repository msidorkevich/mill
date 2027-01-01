package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// autoRetryRepo is a retryHeldRepo whose task g1/a, moved onto main's tip, is held from
// status from for the flaky tests of fixes, each fixed by its own open goal (fixes[test]).
type autoRetryRepo struct {
	retryHeldRepo
	rs    *store.Store // scoped to the repository: fix goals belong to one
	fixes map[string]string
}

func newAutoRetryRepo(t *testing.T, tests ...string) autoRetryRepo {
	t.Helper()
	return autoRetryRepoOf(t, newRetryHeldRepo(t, store.TaskVerified), tests...)
}

// newUnapprovedAutoRetryRepo is newAutoRetryRepo with g1/a held from verified and not approved.
func newUnapprovedAutoRetryRepo(t *testing.T, tests ...string) autoRetryRepo {
	t.Helper()
	held := newRetryHeldRepo(t, store.TaskVerified)
	if err := held.s.ClearApproval(context.Background(), "g1/a", "test"); err != nil {
		t.Fatal(err)
	}
	return autoRetryRepoOf(t, held, tests...)
}

func autoRetryRepoOf(t *testing.T, held retryHeldRepo, tests ...string) autoRetryRepo {
	t.Helper()
	ctx := context.Background()
	h := autoRetryRepo{retryHeldRepo: held, fixes: map[string]string{}}
	rs, err := store.Open(ctx, project.PathsAt(h.root).DB, store.Options{Repo: store.Repo{Root: h.root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.Close() })
	h.rs = rs
	var goals []string
	for _, test := range tests {
		pl := plan.Plan{Goal: "Fix " + test, Assumptions: []string{}, Tasks: []taskspec.Spec{
			{ID: "fix", Title: "Fix " + test, Kind: "test", Spec: "x", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"}}}
		_, id, err := rs.ProposeFlakyFix(ctx, "g1/a", []store.FlakyName{{Kind: store.FlakyTest, Name: test}},
			func([]store.FlakyName) (string, json.RawMessage, error) {
				raw, err := json.Marshal(pl)
				return pl.Goal, raw, err
			})
		if err != nil {
			t.Fatal(err)
		}
		if err := rs.ApproveGoal(ctx, id, pl); err != nil {
			t.Fatal(err)
		}
		h.fixes[test] = id
		goals = append(goals, id)
	}
	// A first sync moves g1/a onto main's tip; then a gate there holds it for the flaky tests,
	// as a sync or keep gate does: its base does not move again.
	if r := h.sync(t); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	h.from = h.task(t, "g1/a").Status
	// The gate that held it was flaky, so no pass is recorded for reuse at its head: from here
	// on the gate runs another command line (same script), whose passes none are recorded yet.
	cfgPath := project.PathsAt(h.root).Config
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(h.gateDir, "gate.sh")
	old := `check_cmd = "sh ` + script + `"`
	if !strings.Contains(string(b), old) {
		t.Fatalf("config lacks %s:\n%s", old, b)
	}
	b = []byte(strings.Replace(string(b), old, `check_cmd = "sh `+script+` held"`, 1))
	if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
		t.Fatal(err)
	}
	br, err := rs.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, h.root, "merge-base", "--is-ancestor", h.tip, br.Name)
	d := store.GateFlakyBlockedData{Attempt: 1, Commands: []string{"go test ./..."},
		Tests: map[string][]string{"go test ./...": tests}, Goals: goals, Phase: "sync", Head: br.HeadSHA}
	if err := rs.HoldFlaky(ctx, "g1/a", h.from, "flaky test: its fix is proposed", d); err != nil {
		t.Fatal(err)
	}
	h.attempts = h.countAttempts(t)
	for _, e := range h.events(t) {
		h.seq = e.Seq
	}
	return h
}

// land makes the fix goal of test land, in main's tip.
func (h autoRetryRepo) land(t *testing.T, test string) {
	t.Helper()
	ctx := context.Background()
	id := h.fixes[test]
	storetest.SetStatus(t, h.rs, id+"/fix", store.TaskLanded)
	if err := h.rs.SetGoalStatus(ctx, id, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := h.rs.AppendEvent(ctx, "task-landed", id, id+"/fix", map[string]string{"commit": h.tip, "method": "squash"}); err != nil {
		t.Fatal(err)
	}
}

// gates is the number of gates run so far, and the head of the last one.
func (h autoRetryRepo) gates(t *testing.T) (int, string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(h.gateDir, "heads"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	lines := strings.Fields(string(b))
	if len(lines) == 0 {
		return 0, ""
	}
	return len(lines), lines[len(lines)-1]
}

// sync runs `mill sync` with an injected clock and millisecond polling.
func (h autoRetryRepo) sync(t *testing.T) result {
	t.Helper()
	var tick atomic.Int64
	base := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base.Add(time.Duration(tick.Add(1)) * time.Millisecond) }
	getenv := func(k string) string {
		if k == store.OpOriginEnv {
			return store.OpOriginAuto
		}
		return os.Getenv(k)
	}
	return runEnv(t, h.root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, Getenv: getenv, Now: now}, "sync")
}

// autoRetries returns the operator-action events of goal g1 of origin auto.
func (h autoRetryRepo) autoRetries(t *testing.T) []store.OperatorActionData {
	t.Helper()
	var out []store.OperatorActionData
	for _, e := range h.events(t) {
		if e.Kind != "operator-action" {
			continue
		}
		var d store.OperatorActionData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Origin == store.OpOriginAuto {
			out = append(out, d)
		}
	}
	return out
}

// wantHeld checks that g1/a is still held, untouched by the pass r.
func (h autoRetryRepo) wantHeld(t *testing.T, r result, gatesBefore int) {
	t.Helper()
	tk := h.task(t, "g1/a")
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != h.from {
		t.Fatalf("g1/a = %s (%s) from %q, want it held from %s\n%s%s", tk.Status, tk.Reason, tk.RestackBlockedFrom, h.from, r.stdout, r.stderr)
	}
	if n, _ := h.gates(t); n != gatesBefore {
		t.Errorf("gates = %d, want %d: a held task was gated", n, gatesBefore)
	}
	if strings.Contains(r.stdout, "retried") || len(h.autoRetries(t)) != 0 {
		t.Errorf("a held task was retried:\n%s", r.stdout)
	}
}

func TestFlakyAutoRetryRetriesTheHeldTaskOnceItsFixLands(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX")
	gates, _ := h.gates(t)
	r := h.sync(t)
	h.wantHeld(t, r, gates)

	h.land(t, "TestX")
	r = h.sync(t)
	h.want(t, h.from, r)
	n, head := h.gates(t)
	if n != gates+1 {
		t.Fatalf("gates = %d, want %d: the retry gates the task once\n%s%s", n, gates+1, r.stdout, r.stderr)
	}
	gitC(t, h.root, "merge-base", "--is-ancestor", h.tip, head) // the gate ran at the new base
}

func TestFlakyAutoRetryKeepsATaskHeldUntilEveryFixLands(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX", "TestY")
	gates, _ := h.gates(t)
	h.land(t, "TestX")
	r := h.sync(t)
	h.wantHeld(t, r, gates)

	h.land(t, "TestY")
	r = h.sync(t)
	h.want(t, h.from, r)
	want := "g1/a: its flaky fix " + h.fixes["TestX"] + ", " + h.fixes["TestY"] + " landed; retried: " + h.from
	if !strings.Contains(r.stdout, want) {
		t.Errorf("sync output lacks %q:\n%s", want, r.stdout)
	}
}

func TestFlakyAutoRetryInARunLimitedToAnotherGoal(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX", "TestY")
	h.land(t, "TestX")
	other := h.fixes["TestY"]
	// The run is limited to the goal of TestY's fix, which is published and only kept.
	storetest.SetStatus(t, h.rs, other+"/fix", store.TaskPublished)
	if err := h.rs.SetGoalStatus(context.Background(), other, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	r := rwRun(t, ctx, h.root, func(ctx context.Context, _ time.Duration) bool {
		if waits++; waits == 1 {
			h.land(t, "TestY")
		}
		if h.task(t, "g1/a").Status != store.TaskBlocked || hung() {
			cancel()
		}
		return rwSleep(ctx)
	}, "run", other)
	if want := "g1/a: its flaky fix " + h.fixes["TestX"] + ", " + other + " landed; retried: "; !strings.Contains(r.stdout, want) {
		t.Fatalf("output lacks %q: %+v", want, r)
	}
}

// retriedHook is an output that calls onRetried once the line of a finished flaky retry is
// printed, before the run looks for what to do next.
type retriedHook struct {
	bytes.Buffer
	onRetried func()
}

func (o *retriedHook) Write(p []byte) (int, error) {
	if o.onRetried != nil && bytes.Contains(p, []byte("landed; retried: ")) {
		f := o.onRetried
		o.onRetried = nil
		f()
	}
	return o.Buffer.Write(p)
}

// runUntilNothingIsWatched runs a plain `mill run` while the fix goal of TestX, the only goal
// watched, is published; the fix lands while the run waits and its merge timer is idle. g1/a must not be
// approved, so nothing is watched once it is verified again. onRetried, when set, is
// called as the retry ends. The run must end by itself, successfully.
func (h autoRetryRepo) runUntilNothingIsWatched(t *testing.T, onRetried func()) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testenv.HangLimit(t))
	defer cancel()
	fix := h.fixes["TestX"]
	storetest.SetStatus(t, h.rs, fix+"/fix", store.TaskPublished)
	if err := h.rs.SetGoalStatus(ctx, fix, store.GoalDone, ""); err != nil {
		t.Fatal(err)
	}
	out := &retriedHook{onRetried: onRetried}
	var errb bytes.Buffer
	var idle atomic.Bool // the merge timer's only check, with its keeper pass, ended
	settled, landed := false, false
	code := Run(ctx, Env{Stdout: out, Stderr: &errb, Dir: h.root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, RunWatch: true,
		KeepWait: func(ctx context.Context, _ time.Duration) bool {
			// A whole round without a pass of the merge timer went by: no pass follows the landing.
			if settled && !landed {
				h.land(t, "TestX")
				landed = true
			}
			settled = idle.Load()
			return rwSleep(ctx)
		},
		MergeWait: func(ctx context.Context, _ time.Duration) bool {
			idle.Store(true)
			<-ctx.Done()
			return false
		}}, []string{"run"})
	r := result{code: code, stdout: out.String(), stderr: errb.String()}
	if ctx.Err() != nil || code != ExitOK || !strings.Contains(r.stdout, "Nothing left to watch") {
		t.Fatalf("the run did not end by itself: %+v", r)
	}
	if want := "g1/a: its flaky fix " + fix + " landed; retried: verified"; !strings.Contains(r.stdout, want) {
		t.Fatalf("output lacks %q: %+v", want, r)
	}
	h.wantGateCommand(t)
	return r
}

// wantGateCommand checks that the gate of g1/a's retry was a gate command, which passed. The
// syncs that set the repository up queue none.
func (h autoRetryRepo) wantGateCommand(t *testing.T) {
	t.Helper()
	c, ok, err := h.rs.LatestEndedCommand(context.Background(), store.CommandGate, "g1/a")
	if err != nil || !ok {
		t.Fatalf("no gate command of g1/a ended (%v): its retry gated it outside the queue", err)
	}
	var in gatecmd.Input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		t.Fatal(err)
	}
	if in.Label != "g1/a sync gate" || c.State != store.CommandDone {
		t.Errorf("gate command = %q, %s (%s); want the sync gate done", in.Label, c.State, c.Outcome)
	}
}

func TestFlakyAutoRetryByTheMergeTimerGatesThroughOneGateCommand(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX")
	h.land(t, "TestX")
	gates, _ := h.gates(t)
	paths := project.PathsAt(h.root)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := testenv.HangContext(t)
	retried := make(chan struct{})
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: out, Dir: h.root, MergeWait: func(ctx context.Context, _ time.Duration) bool {
		close(retried) // called once: it returns only when the timer stops
		<-ctx.Done()
		return false
	}}
	chRunGateQueue(t, ctx, h.rs, cfg, paths)
	// The step is not started, so the checks start no keeper pass: only the timer retries.
	step := &runKeeperStep{env: env, s: h.rs, cfg: cfg, paths: paths, claimer: store.NewClaimer("run-sync")}
	stop := startMergeTimer(ctx, env, h.rs, cfg, paths, "", nil, step)
	defer stop()
	testenv.ReceiveUntil(t, "the merge timer's retry to end", retried, testenv.End{What: "the merge timer", C: step.timerEnd})

	if tk := h.task(t, "g1/a"); tk.Status != h.from {
		t.Fatalf("g1/a = %s (%s), want %s again\n%s", tk.Status, tk.Reason, h.from, out)
	}
	if n, _ := h.gates(t); n != gates+1 {
		t.Errorf("gates = %d, want %d: the retry gates the task once\n%s", n, gates+1, out)
	}
	h.wantGateCommand(t)
}

func TestFlakyAutoRetryAfterTheLastGoalLandedRunsTheDependents(t *testing.T) {
	t.Parallel()
	h := newUnapprovedAutoRetryRepo(t, "TestX")
	b := taskspec.Spec{ID: "b", Title: "B", Kind: "implement", Spec: "write b.txt", Acceptance: []string{"b.txt exists"},
		Checks: []string{"test -f b.txt"}, Owns: []string{}, DependsOn: []string{"a"}, Size: "S"}
	if _, err := h.rs.AddGoalTask(context.Background(), "g1", b, "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	h.script(t, strings.Replace(flakyRetryFiles("b\n"), "a.txt", "b.txt", 1), flakyRetryPass, "")
	r := h.runUntilNothingIsWatched(t, nil)
	if tk := h.task(t, "g1/b"); tk.Status != store.TaskVerified {
		t.Fatalf("g1/b = %s (%s), want it run once g1/a was verified again\n%s%s", tk.Status, tk.Reason, r.stdout, r.stderr)
	}
}

func TestFlakyAutoRetryAfterTheLastGoalLandedRunsAGoalApprovedMeanwhile(t *testing.T) {
	t.Parallel()
	h := newUnapprovedAutoRetryRepo(t, "TestX")
	pl := `{"goal": "Late", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "late", 1) + `]}`
	if r := run(t, h.root, nil, "plan", "--file", writePlan(t, pl)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	h.script(t, flakyRetryFiles("late\n"), flakyRetryPass, "")
	r := h.runUntilNothingIsWatched(t, func() {
		if r := run(t, h.root, nil, "plan", "approve", "g3"); r.code != ExitOK {
			t.Errorf("approve: %+v", r)
		}
	})
	if tk := h.task(t, "g3/late"); tk.Status != store.TaskVerified {
		t.Fatalf("g3/late = %s (%s), want it run by the live run\n%s%s", tk.Status, tk.Reason, r.stdout, r.stderr)
	}
}

func TestFlakyAutoRetryAfterTheLastGoalLandedTakesARetryRequestedMeanwhile(t *testing.T) {
	t.Parallel()
	h := newUnapprovedAutoRetryRepo(t, "TestX")
	pl := `{"goal": "Late", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "late", 1) + `]}`
	for _, args := range [][]string{{"plan", "--file", writePlan(t, pl)}, {"plan", "approve", "g3"}} {
		if r := run(t, h.root, nil, args...); r.code != ExitOK {
			t.Fatalf("%v: %+v", args, r)
		}
	}
	storetest.SetStatus(t, h.rs, "g3/late", store.TaskBlocked)
	h.script(t, flakyRetryFiles("late\n"), flakyRetryPass, "")
	r := h.runUntilNothingIsWatched(t, func() {
		if r := run(t, h.root, nil, "run", "g3", "--retry-blocked"); r.code != ExitOK || !strings.Contains(r.stdout, "retry requested:") {
			t.Errorf("run g3 --retry-blocked: %+v", r)
		}
	})
	if tk := h.task(t, "g3/late"); tk.Status != store.TaskVerified {
		t.Fatalf("g3/late = %s (%s), want it retried by the live run\n%s%s", tk.Status, tk.Reason, r.stdout, r.stderr)
	}
}

func TestFlakyAutoRetryIsRecordedWithOriginAutoAndPrinted(t *testing.T) {
	t.Parallel()
	h := newAutoRetryRepo(t, "TestX")
	h.land(t, "TestX")
	r := h.sync(t)
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	fix := h.fixes["TestX"]
	if want := "g1/a: its flaky fix " + fix + " landed; retried: " + h.from + "\n"; !strings.Contains(r.stdout, want) {
		t.Errorf("sync output lacks %q:\n%s", want, r.stdout)
	}
	got := h.autoRetries(t)
	if len(got) != 1 || got[0].Action != store.OpRetry || got[0].Task != "g1/a" || !strings.Contains(got[0].Detail, fix) {
		t.Fatalf("auto operator actions = %+v, want one retry of g1/a naming %s", got, fix)
	}
	// It is mill acting on its own: no operator retry is counted.
	rows, _, err := h.s.GoalOps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		if n := row.Counts[store.OpRetry]; row.Goal == "g1" && n != nil && *n != 0 {
			t.Errorf("g1 counts %d retries, want 0", *n)
		}
	}
	// The next pass leaves the retried task alone.
	gates, _ := h.gates(t)
	r = h.sync(t)
	if n, _ := h.gates(t); n != gates || strings.Contains(r.stdout, "retried") {
		t.Errorf("a second pass retried g1/a again (gates %d, was %d):\n%s", n, gates, r.stdout)
	}
}
