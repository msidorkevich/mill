package cli

import (
	"bytes"
	"context"
	"database/sql"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// prrGate is a planner runner that stops each request at a barrier: it reports the request on
// started, then waits for release (or for the request's context to end).
type prrGate struct {
	runner.Runner
	started chan struct{}
	release chan struct{}
	open    atomic.Bool // set once released: later requests (the planner's retry) pass at once
}

func (g *prrGate) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if g.open.Load() {
		return g.Runner.Run(ctx, req)
	}
	select {
	case g.started <- struct{}{}:
	case <-ctx.Done():
		return runner.Result{}, ctx.Err()
	}
	select {
	case <-g.release:
		g.open.Store(true)
	case <-ctx.Done():
		return runner.Result{}, ctx.Err()
	}
	return g.Runner.Run(ctx, req)
}

// prrPlan is a `mill plan` of goal in root that is stopped by the gate while the planner runs.
type prrPlan struct {
	root   string
	gate   *prrGate
	cancel context.CancelFunc
	done   chan struct{}
	code   int
	stdout bytes.Buffer
	stderr bytes.Buffer
}

// prrStart starts `mill plan goal` in a goroutine and returns once the planner is running.
// Not parallel: it sets the package-level wrapPlanRunner hook.
func prrStart(t *testing.T, goal string, outputs ...string) *prrPlan {
	t.Helper()
	p := &prrPlan{root: plannerRepo(t, outputs...), done: make(chan struct{})}
	p.gate = &prrGate{started: make(chan struct{}), release: make(chan struct{})}
	wrapPlanRunner = func(r runner.Runner) runner.Runner { p.gate.Runner = r; return p.gate }
	t.Cleanup(func() { wrapPlanRunner = nil })
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	p.cancel = cancel
	t.Cleanup(cancel)
	go func() {
		defer close(p.done)
		p.code = Run(ctx, Env{Stdout: &p.stdout, Stderr: &p.stderr, Dir: p.root}, []string{"plan", goal})
	}()
	testenv.ReceiveUntil(t, "the planner to start", p.gate.started, testenv.End{What: "mill plan returned", C: p.done})
	return p
}

func (p *prrPlan) wait(t *testing.T) {
	t.Helper()
	testenv.Receive(t, "mill plan to return", p.done)
}

// prrEnded reads the goal id of the one plan run row, and whether the run has ended.
func prrEnded(t *testing.T, root string) (goalID string, ended bool) {
	t.Helper()
	db, err := sql.Open("sqlite", project.PathsAt(root).DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var endedAt sql.NullString
	if err := db.QueryRow(`SELECT goal_id, ended_at FROM plan_runs`).Scan(&goalID, &endedAt); err != nil {
		t.Fatalf("read the plan run row: %v", err)
	}
	return goalID, endedAt.Valid
}

func prrListed(t *testing.T, root string) []store.PlanRun {
	t.Helper()
	s := openTestStore(t, root)
	rs, err := s.PlanRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func TestPlanRunRecordListsLiveRunWhilePlannerRuns(t *testing.T) {
	p := prrStart(t, "add a greeting", validPlan)
	rs := prrListed(t, p.root)
	if len(rs) != 1 {
		t.Fatalf("PlanRuns while planning = %+v, want one run", rs)
	}
	if !rs[0].Live || rs[0].GoalText != "add a greeting" || rs[0].RepoRoot != p.root {
		t.Errorf("run = %+v, want live, goal text %q, root %q", rs[0], "add a greeting", p.root)
	}
	close(p.gate.release)
	p.wait(t)
	if p.code != ExitOK {
		t.Fatalf("plan exit %d: %s%s", p.code, p.stdout.String(), p.stderr.String())
	}
}

func TestPlanRunRecordEndsWithCreatedGoalAfterSuccess(t *testing.T) {
	p := prrStart(t, "add a greeting", validPlan)
	close(p.gate.release)
	p.wait(t)
	if p.code != ExitOK {
		t.Fatalf("plan exit %d: %s%s", p.code, p.stdout.String(), p.stderr.String())
	}
	if rs := prrListed(t, p.root); len(rs) != 0 {
		t.Errorf("PlanRuns after a plan = %+v, want none", rs)
	}
	if goal, ended := prrEnded(t, p.root); !ended || goal != "g1" {
		t.Errorf("run ended = %v with goal %q, want ended with g1", ended, goal)
	}
}

func TestPlanRunRecordEndsWithoutGoalAfterInvalidPlan(t *testing.T) {
	p := prrStart(t, "add a greeting", invalidPlan, invalidPlan)
	close(p.gate.release)
	p.wait(t)
	if p.code == ExitOK {
		t.Fatalf("plan of an invalid plan exited 0: %s", p.stdout.String())
	}
	if rs := prrListed(t, p.root); len(rs) != 0 {
		t.Errorf("PlanRuns after an invalid plan = %+v, want none", rs)
	}
	if goal, ended := prrEnded(t, p.root); !ended || goal != "" {
		t.Errorf("run ended = %v with goal %q, want ended with no goal", ended, goal)
	}
}

func TestPlanRunRecordEndsWithoutGoalAfterInterrupt(t *testing.T) {
	p := prrStart(t, "add a greeting", validPlan)
	p.cancel()
	p.wait(t)
	if p.code == ExitOK {
		t.Fatalf("interrupted plan exited 0: %s", p.stdout.String())
	}
	if rs := prrListed(t, p.root); len(rs) != 0 {
		t.Errorf("PlanRuns after an interrupt = %+v, want none", rs)
	}
	if goal, ended := prrEnded(t, p.root); !ended || goal != "" {
		t.Errorf("run ended = %v with goal %q, want ended with no goal", ended, goal)
	}
}
