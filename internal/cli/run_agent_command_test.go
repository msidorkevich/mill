package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests are about who starts the agents of a `mill run` process: the scheduler while one
// runs, which records a command-started event for each, and the run's own worker otherwise.

// racOneAgent are the settings of a run with one agent slot, and room for a task in its gate
// beside the agent.
const racOneAgent = "max_parallel = 1\nmax_parallel_gates = 2\nmax_in_flight = 2\n"

// racConflictRepo is rmrRepo whose child g1/c conflicts with main once racConflict landed its
// parent g1/p; its resolver settles the conflict. Goal g2's task q is scripted but not planned.
// Every resolver and the agent of q log to the returned log.
func racConflictRepo(t *testing.T, g *gates) (root, bare, log string) {
	t.Helper()
	log = filepath.Join(t.TempDir(), "agents")
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	pass := `"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]`
	script := `{"tasks": {
  "g1/p": ` + taskSteps(`{"p.txt": "x\n"}`) + `,
  "g1/c": {"implementer": [{` + done + `, "files": {"c.txt": "x\n"}}], ` + pass + `,
           "resolver": [{"shell": ` + rmrShell(t, log, "", "") + `, "output": {"summary": "kept both sides", "resolved": ["c.txt"]}, "files": {"c.txt": "resolved\n"}}]},
  "g2/q": {"implementer": [{"shell": ` + rmrShell(t, log, "", "") + `, ` + done + `, "files": {"q.txt": "x\n"}}], ` + pass + `}
}}`
	root, bare = rmrRepo(t, g, script, racOneAgent)
	return root, bare, log
}

// racConflict merges g1/p on the forge, in one push with a commit that conflicts with g1/c.
func racConflict(t *testing.T, bare string) {
	t.Helper()
	f := forge(t, bare)
	forgeCommit(t, f, "c.txt", "forge\n", "conflicting c.txt")
	mergeReview(t, f, "g1/p")
}

// racAgent returns the latest agent command of task id with the role, also one that ended.
func racAgent(t *testing.T, s *store.Store, id, role string) (c store.Command, ok bool) {
	t.Helper()
	// Command ids count from 1 without gaps.
	for n := int64(1); ; n++ {
		x, err := s.CommandByID(context.Background(), n)
		if errors.Is(err, store.ErrNotFound) {
			return c, ok
		}
		if err != nil {
			t.Fatal(err)
		}
		if x.Kind != store.CommandAgent || x.TaskID != id {
			continue
		}
		in, err := agentcmd.ParseInput(x)
		if err != nil {
			t.Fatal(err)
		}
		if in.Role == role {
			c, ok = x, true
		}
	}
}

// racByScheduler reports whether a scheduler started agent command c.
func racByScheduler(t *testing.T, s *store.Store, c store.Command) bool {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), c.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == "command-started" && strings.Contains(string(e.Data), `"`+c.Key+`"`) {
			return true
		}
	}
	return false
}

func TestRunAgentCommandSchedulerStartsTheResolverOfAKeeperPass(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := racConflictRepo(t, g)
	approvePlan(t, root, "g2", schedPlan(t, g, "Held", schedTask{id: "q", file: "q.txt", barrier: "g2-q"}))
	s := openTestStore(t, root)
	// The merge timer waits after its first check until p is merged. A check that landed p in the
	// middle of a pass would let that pass publish the approved c before it is restacked.
	merged := make(chan struct{})
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool {
		select {
		case <-merged:
			return rwSleep(ctx)
		case <-ctx.Done():
			return false
		}
	})
	// The scheduler runs q, held in its gate, until the end of the test.
	waitHeld(t, s, r, "g2/q")
	// A pass prints only when it has ended, and the first check started just this one.
	waitSched(t, r, "the first pass to end", func() bool {
		return strings.Contains(r.stdout.String(), "\nGoal g1:\n")
	})
	racConflict(t, bare)
	close(merged)

	// The pass prints what it did when it has ended.
	waitSched(t, r, "the pass that restacks g1/c to finish", func() bool {
		return strings.Contains(r.stdout.String(), "g1/c: restacked onto main")
	})
	racWantResolved(t, s)
	if st, ph := statusOf(t, s, "g2/q"); !inGate(t, s, "g2/q", st, ph) {
		t.Fatalf("g2/q = %s/%s after g1/c was resolved, want still in its gate", st, ph)
	}
	c, ok := racAgent(t, s, "g1/c", "resolver")
	if !ok || c.State != store.CommandDone {
		t.Fatalf("resolver command of g1/c = %+v (%v), want it done\n%s", c, ok, r.stdout)
	}
	if !racByScheduler(t, s, c) {
		t.Errorf("no command-started event of %q: the run's scheduler did not start it", c.Key)
	}
	if most, started := rmrMaxConcurrent(t, log); most != 1 || started != 2 {
		t.Errorf("%d agents started, %d at once; want q's and the resolver, one at a time", started, most)
	}
}

func TestRunAgentCommandDrainWorkerStartsCIFixAttemptsUnderMaxParallel(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	racReplace(t, project.PathsAt(root).Config, loopE2EParallel, racOneAgent)
	// q's agent logs too, so that it is counted with the fixer's.
	racReplace(t, filepath.Join(root, "script.json"), `"g2/q": {"implementer": [{`, `"g2/q": {"implementer": [{"shell": `+rmrShell(t, log, "", "")+`, `)
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt"}))
	s := openTestStore(t, root)
	// g1 is published: the run has nothing to schedule and only keeps it.
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run", "g1")
	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if got := kwrRunning(t, s); len(got) != 1 || got[0] != store.CommandCIFix+" g1/p" {
		t.Fatalf("running keeper work = %v, want the ci-fix of g1/p", got)
	}
	fix, ok := racAgent(t, s, "g1/p", "fix")
	if !ok || fix.State != store.CommandRunning || racByScheduler(t, s, fix) {
		t.Fatalf("fixer command = %+v (%v), want it running and not started by a scheduler", fix, ok)
	}

	// The run takes g2: its scheduler queues q's attempt, which waits for the fixer's slot.
	if o := run(t, root, nil, "run", "g2"); o.code != ExitOK {
		t.Fatalf("request g2: %+v", o)
	}
	waitSched(t, r, "q's attempt to be queued", func() bool {
		c, ok := racAgent(t, s, "g2/q", "implementer")
		if ok && c.State != store.CommandQueued {
			t.Fatalf("q's attempt is %s while the fixer holds the only slot, want queued", c.State)
		}
		return ok
	})
	if !kwrFixerHeld(t, log) {
		t.Fatalf("p's fixer is no longer the only agent started:\n%s", r.stdout)
	}
	g.release(t, "fix")
	waitStatus(t, s, r, "g2/q", store.TaskVerified)
	kwrFixed(t, s, r, bare)
	if most, started := rmrMaxConcurrent(t, log); most != 1 || started != 2 {
		t.Errorf("%d agents started, %d at once; want the fixer and q's, one at a time", started, most)
	}
}

// racReplace replaces the one occurrence of old in the file at path.
func racReplace(t *testing.T, path, old, new string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), old); n != 1 {
		t.Fatalf("%s holds %q %d times, want once:\n%s", path, old, n, b)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRunAgentCommandPassSkipsTheResolverWithoutAFreeSlot(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := racConflictRepo(t, g)
	racConflict(t, bare)
	s := openTestStore(t, root)
	paths := project.PathsAt(root)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	ctx := testenv.HangContext(t)
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: out, Dir: root, SchedulerPoll: groupBPoll, liveConfig: func() config.Config { return cfg }}
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths, claimer: store.NewClaimer("run-sync")}
	desk, slots := agentcmd.NewDesk(), scheduler.NewAgentSlots(1)
	if err := step.start(slots, desk); err != nil {
		t.Fatal(err)
	}
	chRunGateQueue(t, ctx, s, cfg, paths)
	t.Cleanup(drainAgents(ctx, env, s, desk, slots, step.mayDrain, step.resumeDrained))

	release, ok := slots.TryTake()
	if !ok {
		t.Fatal("the only slot is not free")
	}
	step.checkPass(ctx) // lands p and finds c's conflict
	if want := "g1/c: skipped: no agent slot is free (max_parallel)"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if c, ok := racAgent(t, s, "g1/c", "resolver"); ok {
		t.Errorf("the pass queued resolver command %+v without a free slot", c)
	}
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskVerified {
		t.Errorf("g1/c = %s, want it left verified", st)
	}

	release()
	step.checkPass(ctx)
	racWantResolved(t, s)
	if _, started := rmrMaxConcurrent(t, log); started != 1 {
		t.Errorf("%d resolvers started, want 1", started)
	}
}

// racWantResolved checks that g1/c is verified on main with its resolver's c.txt.
func racWantResolved(t *testing.T, s *store.Store) {
	t.Helper()
	tk, err := s.GetTask(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	br, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitC(t, br.Worktree, "show", br.HeadSHA+":c.txt"); tk.Status != store.TaskVerified || br.Base != "main" || got != "resolved" {
		t.Fatalf("g1/c = %s (%s) on %s with c.txt %q, want verified on main and resolved", tk.Status, tk.Reason, br.Base, got)
	}
}

func TestRunAgentCommandKeepWithoutARunStartsItsOwnResolver(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, _ := racConflictRepo(t, g)
	racConflict(t, bare)
	s := openTestStore(t, root)
	if r := groupBRun(t, root, "keep"); r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	racWantResolved(t, s)
	c, ok := racAgent(t, s, "g1/c", "resolver")
	if !ok || c.State != store.CommandDone {
		t.Fatalf("resolver command of g1/c = %+v (%v), want it done", c, ok)
	}
	if racByScheduler(t, s, c) {
		t.Errorf("a scheduler started %q, want `mill keep` to run it itself", c.Key)
	}
}

func TestRunAgentCommandEndOfADrainedAttemptKeepsThePauseOfAScheduler(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root := schedRepoCfg(t, `{"tasks": {"g1/q": `+taskSteps(`{"q.txt": "x\n"}`)+`}}`, racOneAgent)
	approvePlan(t, root, "g1", schedPlan(t, g, "Drained", schedTask{id: "q", file: "q.txt"}))
	s := openTestStore(t, root)
	ctx := testenv.HangContext(t)
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: out, Dir: root, SchedulerPoll: groupBPoll}
	desk, slots := agentcmd.NewDesk(), scheduler.NewAgentSlots(1)
	step := &runKeeperStep{desk: desk, slots: slots}
	t.Cleanup(drainAgents(ctx, env, s, desk, slots, step.mayDrain, step.resumeDrained))

	// attempt runs an attempt through the desk, which the drain worker starts; during runs in it.
	// The worker gives the slot back once it has handled the end, and the pause with it.
	attempt := func(n int, during func(), end agentcmd.End) {
		t.Helper()
		err := agentcmd.Run(agentcmd.WithDesk(ctx, desk), agentcmd.Deps{Store: s, Poll: groupBPoll},
			agentcmd.Input{Task: "g1/q", Attempt: n, Role: "fix"}, 0, "test", agentcmd.Job{Runner: "fake",
				Run: func(context.Context) (agentcmd.End, error) {
					during()
					return end, nil
				}})
		if err != nil {
			t.Fatalf("attempt %d: %v\n%s", n, err, out)
		}
		testenv.Eventually(t, "the worker to give the slot back", slots.Free)
	}
	done := agentcmd.End{State: store.CommandDone}
	expired := agentcmd.End{State: store.CommandFailed, Outcome: "login expired", PauseRunner: "fake"}

	attempt(1, func() {
		step.setScheduling(true)
		desk.Pause("fake") // as an attempt of the scheduler whose login expired does
	}, done)
	if !desk.Paused("fake") {
		t.Error("the end of the drained attempt ended the pause of the running scheduler")
	}
	step.setScheduling(false)
	if desk.Paused("fake") {
		t.Error("the runner is still paused after the scheduler ended")
	}
	// The worker's own attempt finds the login expired after a scheduler started, then without one.
	attempt(2, func() { step.setScheduling(true) }, expired)
	if !desk.Paused("fake") {
		t.Error("the pause is gone while a scheduler runs, which would not learn of the expired login")
	}
	step.setScheduling(false)
	attempt(3, func() {}, expired)
	if desk.Paused("fake") {
		t.Error("the runner is still paused after a drained attempt, and no scheduler runs")
	}
}

func TestRunAgentCommandLoginExpiredWhileADrainedFixerRunsEndsTheRun(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, _, log := kwrRepo(t, g)
	racReplace(t, project.PathsAt(root).Config, loopE2EParallel, "max_parallel = 3\nmax_parallel_gates = 2\nmax_in_flight = 3\n")
	// q's verifier finds the login expired while r is in its gate, which leaves r its verifier to
	// queue.
	racReplace(t, filepath.Join(root, "script.json"), `"g2/q": `+taskSteps(`{"q.txt": "x\n"}`),
		`"g2/r": `+taskSteps(`{"r.txt": "x\n"}`)+`, "g2/q": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"q.txt": "x\n"}}], "verifier": [{"auth_error": "login expired"}]}`)
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt", barrier: "q"}, schedTask{id: "r", file: "r.txt", barrier: "r"}))
	s := openTestStore(t, root)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run", "g1")
	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if o := run(t, root, nil, "run", "g2"); o.code != ExitOK {
		t.Fatalf("request g2: %+v", o)
	}
	waitHeld(t, s, r, "g2/q", "g2/r")
	g.release(t, "q")
	waitSched(t, r, "the run to find the login expired", func() bool {
		return strings.Contains(r.stdout.String(), "fake runner: login rejected")
	})
	g.release(t, "fix")
	waitSched(t, r, "p's fixer to end", func() bool {
		c, ok := racAgent(t, s, "g1/p", "fix")
		return ok && c.State == store.CommandDone
	})
	g.release(t, "r")
	testenv.Receive(t, "the run to end", r.exited)
	if got := r.stdout.String(); !strings.Contains(got, "the fake login expired: ") {
		t.Errorf("the run does not say that the login expired:\n%s", got)
	}
	if st, _ := statusOf(t, s, "g2/r"); st != store.TaskPending {
		t.Errorf("g2/r = %s, want it pending for the next run", st)
	}
}
