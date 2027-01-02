package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests queue the gate fixer of a published task (its restack was blocked, and the gate
// the keeper re-runs is red) and hold that fixer's agent on a barrier: the work the keeper
// queued runs beside everything else, not in the keeper pass.

// kwrRepo makes goal g1 with p and m published on the bare remote, then blocks p's restack and
// moves main, and makes check_cmd red for p until its fixer writes "fixed" into p.txt. The fixer of p logs "s"
// to the returned log when it starts and "e" when it ends, waiting on barrier "fix" between.
func kwrRepo(t *testing.T, g *gates) (root, bare, log string) {
	t.Helper()
	log = filepath.Join(t.TempDir(), "agents")
	var held string
	if err := json.Unmarshal([]byte(rmrShell(t, log, g.dir, "fix")), &held); err != nil {
		t.Fatal(err)
	}
	// Each mill process plays the script from its first step: the setup run writes p.txt, and
	// the fixer, run again in the process under test, finds it, waits and fixes it.
	pShell, err := json.Marshal("if [ -f p.txt ]; then " + held + "; echo fixed > p.txt; else echo x > p.txt; fi")
	if err != nil {
		t.Fatal(err)
	}
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	script := `{"tasks": {
  "g1/p": {"implementer": [{"shell": ` + string(pShell) + `, ` + done + `}], "verifier": [` + verdict + `]},
  "g1/m": ` + taskSteps(`{"m.txt": "x\n"}`) + `,
  "g2/q": ` + taskSteps(`{"q.txt": "x\n"}`) + `
}}`
	root = schedRepoCfg(t, script, loopE2EParallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Fixer and merge", schedTask{id: "p", file: "p.txt"}, schedTask{id: "m", file: "m.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare = addRemote(t, root)
	for _, id := range []string{"g1/p", "g1/m"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g1/p", "g1/m"} {
		if st, _ := statusOf(t, s, id); st != store.TaskPublished {
			t.Fatalf("%s = %s, want published", id, st)
		}
	}
	// The keeper re-gates p, whose restack is blocked, and finds the gate red.
	if err := s.BlockRestack(context.Background(), "g1/p", store.TaskPublished, "sync: restacking onto main failed"); err != nil {
		t.Fatal(err)
	}
	path := project.PathsAt(root).Config
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// The keeper's re-gate of p is a gate command, which reads the machine's load: with
	// gate_max_load = 0 it never waits for a loaded machine's load to drop.
	cfg := "gate_max_load = 0\n" + strings.Replace(string(raw), `check_cmd = "true"`, `check_cmd = "! test -f p.txt || grep -q fixed p.txt"`, 1)
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	// main moves on the forge: the keeper restacks p onto it and re-runs its gate.
	f := forge(t, bare)
	forgeCommit(t, f, "base.txt", "moved\n", "move main")
	gitC(t, f, "push", "-q", "origin", "main")
	return root, bare, log
}

// kwrFixerHeld reports whether p's fixer started and has not ended.
func kwrFixerHeld(t *testing.T, log string) bool {
	t.Helper()
	most, started := rmrMaxConcurrent(t, log)
	b, err := os.ReadFile(log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return started == 1 && most == 1 && !strings.Contains(string(b), "e")
}

// pruKeeperWork returns the commands of q that are not agents: an agent that runs has a command
// of its own beside the keeper work it runs in.
func pruKeeperWork(q []store.Command) []store.Command {
	var out []store.Command
	for _, c := range q {
		if c.Kind != store.CommandAgent {
			out = append(out, c)
		}
	}
	return out
}

// kwrRunning lists the keeper work items running for a task, as "kind task", without the
// agents. The fixer of p runs in p's queued gate (red at the restacked head) or ci-fix item.
// Repository gates (no task) are left out: the pass's combined check of the published branches
// queues one, which may or may not still be running next to the fixer.
func kwrRunning(t *testing.T, s *store.Store) []string {
	t.Helper()
	q, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, w := range pruKeeperWork(q) {
		if w.State == store.CommandRunning && w.TaskID != "" {
			out = append(out, w.Kind+" "+w.TaskID)
		}
	}
	return out
}

// kwrFixed waits until p's fixer ended, its keeper work is done and p is published again with
// the fix.
func kwrFixed(t *testing.T, s *store.Store, r *asyncRun, bare string) {
	t.Helper()
	waitSched(t, r, "p's queued fixer to finish and p to be re-published with the fix", func() bool {
		q, err := s.CommandQueue(context.Background())
		if err != nil || len(q) != 0 {
			return false
		}
		st, _ := statusOf(t, s, "g1/p")
		ref := remoteRefs(t, bare)["refs/heads/review/g1/p"]
		return st == store.TaskPublished && ref != "" && strings.Contains(gitC(t, bare, "show", ref+":p.txt"), "fixed")
	})
}

func TestRunStartsTaskWhileCIFixerRuns(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	s := openTestStore(t, root)
	f := forge(t, bare)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// The run's keeper pass queues p's fixer and the run's scheduler runs it; it is held.
	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if got := kwrRunning(t, s); len(got) != 1 || !strings.HasSuffix(got[0], " g1/p") {
		t.Fatalf("running keeper work = %v, want the queued gate or CI fixer of g1/p", got)
	}
	// While it runs, a goal approved now starts and finishes, and m's merged PR lands.
	approvePlan(t, root, "g2", schedPlan(t, g, "Other", schedTask{id: "q", file: "q.txt"}))
	mergeReview(t, f, "g1/m")
	waitStatus(t, s, r, "g2/q", store.TaskVerified)
	waitStatus(t, s, r, "g1/m", store.TaskLanded)
	if !kwrFixerHeld(t, log) {
		t.Fatalf("p's fixer is no longer held after q ran and m landed:\n%s", r.stdout)
	}
	g.release(t, "fix")
	kwrFixed(t, s, r, bare)
}

func TestRunWatchDrainsCommand(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	s := openTestStore(t, root)
	f := forge(t, bare)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// The run's watch pass queues p's fixer and its worker runs it; it is held.
	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if got := kwrRunning(t, s); len(got) != 1 || !strings.HasSuffix(got[0], " g1/p") {
		t.Fatalf("running keeper work = %v, want the queued gate or CI fixer of g1/p", got)
	}
	// The passes go on meanwhile: m's merged PR lands.
	mergeReview(t, f, "g1/m")
	waitStatus(t, s, r, "g1/m", store.TaskLanded)
	if !kwrFixerHeld(t, log) {
		t.Fatalf("p's fixer is no longer held after m landed:\n%s", r.stdout)
	}
	g.release(t, "fix")
	kwrFixed(t, s, r, bare)
}

// The CI fixer the watch drain runs queues its gate as a gate command: the run's gate worker,
// with the run's keeper-work claimer, runs it, and no executor of the fixer's own does. While
// the fixer's gate is queued, the run's gate worker is busy with a held gate command on m, so
// an executor of the fixer's own would be the only one free to claim it.
func TestRunWatchDrainRunsFixerGateOnTheRunsGateWorker(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	s := openTestStore(t, root)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")
	ctx := context.Background()

	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	q, err := s.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var fixer store.Command
	for _, c := range pruKeeperWork(q) {
		if c.State == store.CommandRunning && c.TaskID == "g1/p" {
			fixer = c
		}
	}
	if fixer.Kind != store.CommandCIFix || fixer.Holder == "" {
		t.Fatalf("keeper work = %+v, want a running ci-fix command of g1/p", q)
	}
	// The run's gate worker runs a held gate command on m.
	br, err := s.GetBranch(ctx, "g1/m")
	if err != nil {
		t.Fatal(err)
	}
	cmd := g.hold("blk")
	blk, err := gatecmd.Queue(ctx, s, gatecmd.Input{Commit: br.HeadSHA, TaskID: "g1/m", Cmds: []string{cmd},
		Fingerprint: store.GateFingerprint(cmd, nil, nil, nil), Label: "g1/m", LogDir: t.TempDir(), Root: root}, 1, "test hold", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	waitSched(t, r, "the held gate command on g1/m to run", func() bool {
		c, err := s.CommandByID(ctx, blk)
		if err != nil {
			t.Fatal(err)
		}
		return c.State == store.CommandRunning
	})
	// The fixer ends its agent and queues its gate.
	g.release(t, "fix")
	var gate int64
	waitSched(t, r, "p's fixer to queue its gate", func() bool {
		q, err := s.CommandQueue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range q {
			if c.Kind == store.CommandGate && c.TaskID == "g1/p" && c.ID > fixer.ID {
				gate = c.ID
			}
		}
		return gate != 0
	})
	g.release(t, "blk")
	kwrFixed(t, s, r, bare)
	for _, id := range []int64{blk, gate} {
		c, err := s.CommandByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if c.State != store.CommandDone || c.Holder != fixer.Holder {
			t.Errorf("gate command %d (%s) = %s, claimed by %q; want done, claimed by the run's gate worker %q", c.ID, c.TaskID, c.State, c.Holder, fixer.Holder)
		}
		if want := fmt.Sprintf("%s: gate command %d started", c.TaskID, c.ID); !strings.Contains(r.stdout.String(), want) {
			t.Errorf("stdout lacks %q: the run's gate worker did not run gate command %d:\n%s", want, c.ID, r.stdout)
		}
	}
}

// A keeper pass waits for the gate commands it queues (a combined check's probe, a re-gate):
// one queued behind a held CI fixer of another task would hold the pass, and with it every
// later pass, so no merge would land its dependents onto the base.
func TestRunRunsGateCommandWhileCIFixerHeld(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	s := openTestStore(t, root)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if got := kwrRunning(t, s); len(got) != 1 || !strings.HasSuffix(got[0], " g1/p") {
		t.Fatalf("running keeper work = %v, want the queued gate or CI fixer of g1/p", got)
	}
	// A gate command on m, queued as a combined check queues its probe, runs while p's fixer is
	// held.
	br, err := s.GetBranch(context.Background(), "g1/m")
	if err != nil {
		t.Fatal(err)
	}
	counter := filepath.Join(t.TempDir(), "counter")
	cmd := "echo ran >> " + testenv.Quote(counter)
	id, err := gatecmd.Queue(context.Background(), s, gatecmd.Input{Commit: br.HeadSHA, TaskID: "g1/m", Cmds: []string{cmd},
		Fingerprint: store.GateFingerprint(cmd, nil, nil, nil), Label: "g1/m", LogDir: t.TempDir(), Root: root}, 1, "test probe", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var c store.Command
	waitSched(t, r, "the gate command on g1/m to end while p's fixer is held", func() bool {
		if c, err = s.CommandByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return c.State != store.CommandQueued && c.State != store.CommandRunning
	})
	if c.State != store.CommandDone {
		t.Fatalf("gate command on g1/m = %+v, want done\n%s", c, r.stdout)
	}
	if b, err := os.ReadFile(counter); err != nil || strings.Count(string(b), "ran\n") != 1 {
		t.Fatalf("check_cmd counter = %q, %v; want one run", b, err)
	}
	// The fixer stayed held and keeps its claim on p.
	if !kwrFixerHeld(t, log) {
		t.Fatalf("p's fixer is no longer held after the gate command ran:\n%s", r.stdout)
	}
	if got := kwrRunning(t, s); len(got) != 1 || !strings.HasSuffix(got[0], " g1/p") {
		t.Fatalf("running keeper work = %v, want only the fixer of g1/p", got)
	}
	g.release(t, "fix")
	kwrFixed(t, s, r, bare)
}

func TestKeepOnceRunsGateFixerInline(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := kwrRepo(t, g)
	s := openTestStore(t, root)
	g.release(t, "fix")
	res := runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, "keep")
	if res.code != ExitOK {
		t.Fatalf("mill keep: %+v", res)
	}
	// The one-shot pass ran the fixer itself: nothing is left queued, and p is re-published.
	if q, err := s.CommandQueue(context.Background()); err != nil || len(q) != 0 {
		t.Fatalf("keeper work queue = %+v (%v), want empty", q, err)
	}
	if _, started := rmrMaxConcurrent(t, log); started != 1 {
		t.Fatalf("fixer started %d times, want 1:\n%s", started, res.stdout)
	}
	ref := remoteRefs(t, bare)["refs/heads/review/g1/p"]
	if got := gitC(t, bare, "show", ref+":p.txt"); !strings.Contains(got, "fixed") {
		t.Fatalf("published p.txt = %q, want the fix:\n%s", got, res.stdout)
	}
}
