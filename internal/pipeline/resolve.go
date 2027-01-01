package pipeline

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// AgentOutcome is how one resolver run ended. Exactly one of Stop, Reason or a usable
// Output describes it: Stop means the task must stop (budget, rate limit, interruption,
// timeout); Reason means the run failed or its answer was unusable.
type AgentOutcome struct {
	Attempt int                   `json:"attempt"`
	Status  string                `json:"status"` // the runner status
	Output  prompt.ResolverOutput `json:"output"`
	Reason  string                `json:"reason,omitempty"`
	Stop    string                `json:"stop,omitempty"`
	// RateLimited is true when the run hit the account's usage limit; ResetsAt is when it
	// resets, when known.
	RateLimited bool      `json:"rate_limited,omitempty"`
	ResetsAt    time.Time `json:"resets_at,omitempty"`
	// LimitRunner names the runner that hit the usage limit, when RateLimited.
	LimitRunner string       `json:"limit_runner,omitempty"`
	Usage       budget.Usage `json:"usage"` // this run's usage
	// BudgetRef is the task or goal whose budget caused Stop, when a budget did.
	BudgetRef string `json:"budget_ref,omitempty"`
}

// Resolve runs the resolver agent in dir (a worktree stopped on conflicts) as the task's
// next attempt. It does not touch git: the caller stages the files and continues. A returned
// error means mill itself failed; a failed run is reported in the outcome.
func (p *Pipeline) Resolve(ctx context.Context, taskID string, in prompt.ResolverInput, dir string) (AgentOutcome, error) {
	// A resolver started by the pipeline itself records OriginResolve; an origin the caller
	// set (the keeper's) is kept.
	if _, ok := attemptOrigin(ctx); !ok {
		ctx = WithAttemptOrigin(ctx, store.OriginResolve)
	}
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return AgentOutcome{}, err
	}
	limits := p.Cfg.AttemptBudget(t.Size)
	prev, err := p.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return AgentOutcome{}, err
	}
	n := prev + 1
	model, why, onRunnerModel := p.runnerModel(runner.RoleResolver)
	if !onRunnerModel {
		model, why = p.Cfg.TaskModel(t.Size, t.Complexity, t.Model)
	}
	if model == "" {
		return AgentOutcome{Attempt: n, Stop: why}, nil
	}
	st, err := p.startAttempt(ctx, t, n, runner.RoleResolver, limits, true)
	if err != nil || st.id == 0 {
		return AgentOutcome{Stop: st.stop, BudgetRef: st.budget}, err
	}
	logDir := filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", n))
	in.CheckCmd, in.RunsCheck = p.Cfg.CheckCmd, p.Cfg.ImplementerRunsCheck
	ar, err := p.agent(ctx, t, st.id, n, runner.RoleResolver, model, why, prompt.Resolver(in), prompt.ResolverSchema, ImplementerTools, limits, p.Cfg.Runner.AttemptTimeout.Duration, dir, logDir)
	out := AgentOutcome{Attempt: n, Status: string(ar.res.Status), Usage: ar.res.Usage,
		Stop: ar.stop, RateLimited: ar.rateLimited, ResetsAt: ar.res.ResetsAt}
	if ar.rateLimited {
		out.LimitRunner = p.runnerName(runner.RoleResolver)
	}
	if err != nil || out.Stop != "" {
		return out, err
	}
	if ar.res.Status != runner.StatusOK {
		out.Reason = "the resolver run failed: " + ar.res.Error
		return out, nil
	}
	res, perr := prompt.ParseResolver(ar.res.Output)
	if perr != nil {
		out.Reason = "the resolver's answer was unusable: " + perr.Error()
		return out, nil
	}
	out.Output = res
	return out, nil
}

// Verify runs the verifier on the task branch's current head against its starting point,
// as the task's next attempt. It records a task-verdict event, records the non-blocking
// findings as follow-ups, and leaves the task status alone. A non-empty stop means the run had to stop (budget, rate limit, interruption,
// timeout) and verdict is empty.
func (p *Pipeline) Verify(ctx context.Context, taskID string) (_ prompt.VerifierOutput, stop string, err error) {
	v, st, err := p.VerifyHead(ctx, taskID)
	return v, st.Reason, err
}

// VerifyStop is why VerifyHead had to stop; the zero value when it did not.
type VerifyStop struct {
	Reason    string
	BudgetRef string // the task or goal whose budget does not cover the verifier, when that is the stop
}

// VerifyHead is Verify, whose stop also carries the budget that caused it.
func (p *Pipeline) VerifyHead(ctx context.Context, taskID string) (_ prompt.VerifierOutput, stop VerifyStop, err error) {
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	br, err := p.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("task %s has no branch to verify: %w", t.ID, err)
	}
	startSHA := br.StartSHA
	if startSHA == "" {
		startSHA = br.BaseSHA
	}
	limits := p.Cfg.AttemptBudget(t.Size)
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("read the head of %s in %s: %w", br.Name, br.Worktree, err)
	}
	prev, err := p.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	n := prev + 1
	impl, err := p.latestImplementerModel(ctx, t.ID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	if impl == "" {
		// No implementer attempt recorded a model: use what the implementer would run on.
		var why string
		if impl, why, err = p.implementerModel(ctx, t, n); err != nil {
			return prompt.VerifierOutput{}, VerifyStop{}, err
		}
		if impl == "" {
			return prompt.VerifierOutput{}, VerifyStop{Reason: why}, nil
		}
	}
	verModel, verWhy := p.verifierModel(impl)
	st, err := p.startAttempt(ctx, t, n, runner.RoleVerifier, limits, true)
	if err != nil || st.id == 0 {
		return prompt.VerifierOutput{}, VerifyStop{Reason: st.stop, BudgetRef: st.budget}, err
	}
	ran := false
	defer func() {
		if !ran {
			err = errors.Join(err, p.cancelStart(ctx, st.id))
		}
	}()
	logDir := filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", n))

	diff, err := gitx.Diff(ctx, br.Worktree, startSHA)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	stat, err := gitx.DiffStat(ctx, br.Worktree, startSHA)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	if err := writeFile(filepath.Join(logDir, "diff.patch"), diff); err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	var outside []string
	if p.Cfg.OwnsPolicy != "off" {
		files, err := gitx.ChangedFiles(ctx, br.Worktree, startSHA)
		if err != nil {
			return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("list changed files of %s: %w", br.Name, err)
		}
		owns, err := p.effectiveOwns(ctx, t)
		if err != nil {
			return prompt.VerifierOutput{}, VerifyStop{}, err
		}
		outside = plan.OutsideOwns(owns, files)
	}
	g := gate.Result{Reason: "mill runs the gate separately on this head; review the change itself"}
	sibs, err := p.siblings(ctx, t)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	// The head being verified may be newer than the recorded one.
	br.HeadSHA = head
	bc, err := p.baseChanges(ctx, t, br, n)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	requests, err := ScopeRequests(ctx, p.Store, t.ID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	scopeFiles, err := p.Store.TaskScopeFiles(ctx, t.ID)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("read the scope files of %s for the verifier prompt: %w", t.ID, err)
	}
	verPrompt := prompt.Verifier(prompt.VerifierInput{ScopeFiles: scopeFiles, Task: t.Spec, BaseSHA: startSHA, Diff: diff, DiffStat: stat, Gate: g, OutsideOwns: outside, Siblings: sibs, BaseChanged: bc.Files, BaseChangedStat: bc.Stat, Requests: requests})
	ran = true
	vr, err := p.agent(ctx, t, st.id, n, runner.RoleVerifier, verModel, verWhy, verPrompt, prompt.VerifierSchema, VerifierTools, limits, p.Cfg.Runner.AttemptTimeout.Duration, br.Worktree, logDir)
	if err != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, err
	}
	if vr.stop != "" {
		return prompt.VerifierOutput{}, VerifyStop{Reason: vr.stop}, nil
	}
	if vr.res.Status != runner.StatusOK {
		return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("the verifier could not complete its review of %s: %s; run the verification again", t.ID, vr.res.Error)
	}
	verdict, perr := prompt.ParseVerifier(vr.res.Output)
	if perr != nil {
		return prompt.VerifierOutput{}, VerifyStop{}, fmt.Errorf("the verifier's answer for %s was unusable: %w; run the verification again", t.ID, perr)
	}
	if _, err := p.Store.AppendEvent(ctx, "task-verdict", "", t.ID, map[string]any{"attempt": n, "head": head, "verdict": verdict}); err != nil {
		return verdict, VerifyStop{}, err
	}
	if _, _, err := p.recordNonBlocking(ctx, t.ID, n, verdict.Findings); err != nil {
		return verdict, VerifyStop{}, err
	}
	p.logf("%s a%d verdict   %s: %s", t.ID, n, verdict.Verdict, strx.OneLineMax(verdict.Summary, 160))
	return verdict, VerifyStop{}, nil
}

// RecordGateFailure records a failed gate's commands as the findings of a new attempt
// number, so the next Run starts its implementer with them.
func (p *Pipeline) RecordGateFailure(ctx context.Context, taskID string, g gate.Result) error {
	prev, err := p.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		return err
	}
	findings := gateFindings(g)
	if len(findings) == 0 {
		return fmt.Errorf("gate result for %s has no failed command to record", taskID)
	}
	return p.recordFindings(ctx, taskID, prev+1, findings)
}
