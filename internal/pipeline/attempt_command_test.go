package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// pruCommands returns every agent command of task id, in the order they were queued.
func pruCommands(t *testing.T, e *env, id string) []store.Command {
	t.Helper()
	ctx := context.Background()
	last, _, err := e.p.Store.LatestEndedCommand(ctx, store.CommandAgent, id)
	if err != nil {
		t.Fatal(err)
	}
	maxID := last.ID
	for _, c := range prcQueued(t, e) {
		maxID = max(maxID, c.ID)
	}
	var out []store.Command
	for n := int64(1); n <= maxID; n++ {
		c, err := e.p.Store.CommandByID(ctx, n)
		if errors.Is(err, store.ErrNotFound) {
			continue // joining a queued command uses up an id
		}
		if err != nil {
			t.Fatal(err)
		}
		if c.Kind == store.CommandAgent && c.TaskID == id {
			out = append(out, c)
		}
	}
	return out
}

// pruList describes commands as "a<attempt> <role> <state>".
func pruList(t *testing.T, cmds []store.Command) []string {
	t.Helper()
	var out []string
	for _, c := range cmds {
		in, err := agentcmd.ParseInput(c)
		if err != nil {
			t.Fatal(err)
		}
		if in.Task != c.TaskID {
			t.Errorf("command %d of %s has the input of %s", c.ID, c.TaskID, in.Task)
		}
		out = append(out, fmt.Sprintf("a%d %s %s", in.Attempt, in.Role, c.State))
	}
	return out
}

func pruScript(files ...string) runner.Script {
	s := runner.Script{}
	for _, f := range files {
		s[runner.RoleImplementer] = append(s[runner.RoleImplementer], impl(map[string]string{f: "x\n"}))
		s[runner.RoleVerifier] = append(s[runner.RoleVerifier], verdict("pass"))
	}
	return s
}

// pruStart starts a run of task id; the End is closed when it returns.
func pruStart(e *env, ctx context.Context, id string) (<-chan gateSlotPipelineResult, testenv.End) {
	done, ended := make(chan gateSlotPipelineResult, 1), make(chan struct{})
	go func() {
		defer close(ended)
		out, err := e.p.Run(ctx, id)
		done <- gateSlotPipelineResult{out, err}
	}()
	return done, testenv.End{What: "the run of " + id, C: ended}
}

func TestAttemptCommandsOfAVerifiedTaskEndDone(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", pruScript("a.txt"), nil)
	e.task(t, "t1")
	requestsVerified(t, e, "t1")
	wantList(t, "agent commands", pruList(t, pruCommands(t, e, "t1")), "a1 implementer done", "a1 verifier done")
}

func TestAttemptCommandOfAKeeperFixerHasTheRoleFix(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{store.OriginKeepFix, store.OriginKeepCIFix} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "true", pruScript("a.txt", "b.txt"), nil)
			e.task(t, "t1")
			requestsVerified(t, e, "t1")
			out, err := e.p.Run(WithAttemptOrigin(context.Background(), origin), "t1")
			if err != nil || out.Status != store.TaskVerified {
				t.Fatalf("fixer run = %+v, %v\n%s", out, err, e.out)
			}
			wantList(t, "agent commands", pruList(t, pruCommands(t, e, "t1")),
				"a1 implementer done", "a1 verifier done", "a2 fix done", "a2 verifier done")
			wantList(t, "attempts", prcAttempts(t, e, "t1"), "implementer ok", "verifier ok", "implementer ok", "verifier ok")
		})
	}
}

func TestAttemptCommandLeftQueuedByAStoppedRunIsRunByTheNext(t *testing.T) {
	t.Parallel()
	e := reserveSetup(t, map[string]runner.Script{"g1/b": reservePass("b.txt", 0.1)})
	end := reserveHold(t, e, "g1/a", 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, ended := pruStart(e, ctx, "g1/b")
	prcWaitBudget(t, e, ended)
	cancel()
	r := testenv.ReceiveUntil(t, "the stopped run to end", done, ended)
	if r.err != nil || r.out.Status != store.TaskBlocked || r.out.Reason != "interrupted" {
		t.Fatalf("stopped run = %+v, %v\n%s", r.out, r.err, e.out)
	}
	queued := pruCommands(t, e, "g1/b")
	wantList(t, "agent commands after the stop", pruList(t, queued), "a1 implementer queued")

	end(0.1)
	requestsVerified(t, e, "g1/b")
	cmds := pruCommands(t, e, "g1/b")
	wantList(t, "agent commands", pruList(t, cmds), "a1 implementer done", "a1 verifier done")
	if cmds[0].ID != queued[0].ID {
		t.Errorf("the implementer ran as command %d, want the queued command %d", cmds[0].ID, queued[0].ID)
	}
	if n := reserveCalls(e, "g1/b", runner.RoleImplementer); n != 1 {
		t.Errorf("the implementer ran %d times, want once", n)
	}
}

func TestAttemptCommandOfATimedOutImplementerIsFollowedByOneWithTwiceTheTimeout(t *testing.T) {
	t.Parallel()
	e := ttrEnv(t, runner.Script{}, 3, &ttrRunner{hang: []int{1, 2}})
	if out := e.run(t, "t1"); out.Status != store.TaskBlocked {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	cmds := pruCommands(t, e, "t1")
	wantList(t, "agent commands", pruList(t, cmds), "a1 implementer failed", "a2 implementer failed")
	wantList(t, "outcomes", []string{cmds[0].Outcome, cmds[1].Outcome},
		"implementer timed out after 20ms in attempt 1", "implementer timed out after 40ms in attempt 2")
	evs := e.events(t, "t1", "worktree-saved")
	if len(evs) != 2 {
		t.Fatalf("worktree-saved events = %v, want one of each attempt\n%s", evs, e.out)
	}
	for _, ev := range evs {
		patch, _ := ev["patch"].(string)
		if data, err := os.ReadFile(patch); err != nil || !strings.Contains(string(data), "+wip") {
			t.Errorf("patch %q = %q, %v; want the work of the timed-out attempt", patch, data, err)
		}
	}
}

// pruDeadlineRunner records the deadline of the implementer's run.
type pruDeadlineRunner struct {
	runner.Runner
	deadline time.Time
}

func (r *pruDeadlineRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role == runner.RoleImplementer {
		r.deadline, _ = ctx.Deadline()
	}
	return r.Runner.Run(ctx, req)
}

func TestAttemptCommandWaitDoesNotUseUpTheTimeoutAndItsRequestsJoinThePrompt(t *testing.T) {
	t.Parallel()
	e := reserveSetup(t, map[string]runner.Script{"g1/b": reservePass("b.txt", 0.1)})
	timeout := testenv.HangLimit(t)
	e.p.Cfg.Runner.AttemptTimeout = config.Duration{Duration: timeout}
	r := &pruDeadlineRunner{Runner: e.fake}
	e.p.Runner = r
	end := reserveHold(t, e, "g1/a", 2)
	done, ended := pruStart(e, context.Background(), "g1/b")
	prcWaitBudget(t, e, ended)
	if _, err := e.p.Store.AppendEvent(context.Background(), "attempt-findings", "", "g1/b", map[string]any{
		"attempt": 0, "findings": []prompt.Finding{{Source: "operator", Issue: "say hello world"}}}); err != nil {
		t.Fatal(err)
	}
	waited := time.Now()
	end(0.1)
	if res := testenv.ReceiveUntil(t, "the run to end", done, ended); res.err != nil || res.out.Status != store.TaskVerified || res.out.Attempts != 1 {
		t.Fatalf("outcome = %+v, %v\n%s", res.out, res.err, e.out)
	}
	if r.deadline.Before(waited.Add(timeout)) {
		t.Errorf("the agent had to end by %s, less than %s after its wait ended at %s", r.deadline, timeout, waited)
	}
	if ps := prompts(e.fake, runner.RoleImplementer); len(ps) != 1 || !strings.Contains(requestsSection(ps[0]), "say hello world") {
		t.Errorf("the implementer's prompt lacks the request made during the wait: %q", ps)
	}
}

// pruPauseSlot is the agent slot of a run whose runner is paused once the slot was given up.
type pruPauseSlot struct{ paused bool }

func (s *pruPauseSlot) Acquire(context.Context) error {
	if s.paused {
		return ErrAgentsPaused
	}
	return nil
}
func (s *pruPauseSlot) Release() { s.paused = true }

func TestAttemptCommandWhoseRunnerIsPausedDuringTheWaitIsNoAttempt(t *testing.T) {
	t.Parallel()
	e := reserveSetup(t, map[string]runner.Script{})
	end := reserveHold(t, e, "g1/a", 2)
	done, ended := pruStart(e, WithAgentSlot(context.Background(), &pruPauseSlot{}), "g1/b")
	prcWaitBudget(t, e, ended)
	end(0.1)
	r := testenv.ReceiveUntil(t, "the run to end", done, ended)
	if r.err != nil || r.out.Status != store.TaskPending || r.out.Reason != AuthReason("fake") || r.out.Attempts != 0 || r.out.AuthExpired {
		t.Fatalf("outcome = %+v, %v\n%s", r.out, r.err, e.out)
	}
	if as := prcAttempts(t, e, "g1/b"); len(as) != 0 {
		t.Errorf("attempts = %v, want none", as)
	}
	wantList(t, "agent commands", pruList(t, pruCommands(t, e, "g1/b")), "a1 implementer queued")
}

func TestAttemptCommandOfADeadProcessIsFollowedByTheNextAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "true", pruScript("a.txt"), nil)
	e.task(t, "t1")
	// A process that no longer exists left attempt 1 running; its pid is above every pid_max.
	in := agentcmd.Input{Task: "t1", Attempt: 1, Role: string(runner.RoleImplementer)}
	input, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.p.Store.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandAgent, TaskID: "t1", Key: agentcmd.Key(in), Input: input}, time.Now()); err != nil {
		t.Fatal(err)
	}
	dead := store.Claimer{Owner: "1073741823-aa-bb", PID: 1073741823, Command: "run"}
	if _, ok, err := e.p.Store.ClaimCommand(ctx, dead, time.Now(), store.ClaimFilter{Kinds: []string{store.CommandAgent}}); err != nil || !ok {
		t.Fatalf("claim as the dead process: %v, %v", ok, err)
	}
	if err := e.p.Store.SetTaskStatus(ctx, "t1", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.p.Store.StartAttemptOrigin(ctx, "t1", 1, store.RoleImplementer, store.OriginRun); err != nil {
		t.Fatal(err)
	}
	if _, n, err := e.p.Store.RecoverInterrupted(ctx, nil); err != nil || n != 1 {
		t.Fatalf("recovered %d attempts, %v; want 1", n, err)
	}

	requestsVerified(t, e, "t1")
	wantList(t, "attempts", prcAttempts(t, e, "t1"), "implementer "+store.AttemptAbandoned, "implementer ok", "verifier ok")
	cmds := pruCommands(t, e, "t1")
	wantList(t, "agent commands", pruList(t, cmds), "a1 implementer failed", "a2 implementer done", "a2 verifier done")
	if cmds[0].Outcome != store.AgentInterrupted {
		t.Errorf("outcome of the dead process's command = %q, want %q", cmds[0].Outcome, store.AgentInterrupted)
	}
}
