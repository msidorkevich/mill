package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// implementerModel picks the model for implementer attempt n of t: the task's base
// model, escalated one tier for every earlier implementer attempt whose findings were
// recorded. An implementer on opencode or codex always runs on its configured model of that
// runner, without escalation.
// An empty model means the config has no mapping; why then says what to add.
func (p *Pipeline) implementerModel(ctx context.Context, t store.Task, n int) (model, why string, err error) {
	if m, why, ok := p.runnerModel(runner.RoleImplementer); ok {
		return m, why, nil
	}
	base, baseWhy := p.Cfg.TaskModel(t.Size, t.Complexity, t.Model)
	if base == "" {
		return "", baseWhy, nil
	}
	failed, err := p.failedImplementerAttempts(ctx, t.ID, n)
	if err != nil {
		return "", "", err
	}
	model = p.Cfg.Escalate(base, len(failed))
	if model != base {
		return model, fmt.Sprintf("escalated after attempt %d failed", failed[len(failed)-1]), nil
	}
	return base, baseWhy, nil
}

// failedImplementerAttempts lists, in ascending order, the numbers of the implementer
// attempts of a task before attempt n that have findings recorded. An attempt that could not
// reach the API is never one of them.
func (p *Pipeline) failedImplementerAttempts(ctx context.Context, taskID string, n int) ([]int, error) {
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the attempts of %s: %w", taskID, err)
	}
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	withFindings := map[int]bool{}
	for _, ev := range evs {
		if ev.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Attempt int `json:"attempt"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return nil, fmt.Errorf("read the findings event %d of %s: %w", ev.Seq, taskID, err)
		}
		withFindings[d.Attempt] = true
	}
	var out []int
	seen := map[int]bool{}
	for _, a := range attempts {
		if a.N >= n || seen[a.N] || !withFindings[a.N] {
			continue
		}
		if a.Role != store.RoleImplementer || a.Status == string(runner.StatusUnreachable) {
			continue
		}
		seen[a.N] = true
		out = append(out, a.N)
	}
	slices.Sort(out)
	return out, nil
}

// runnerModel returns the configured model of role, the same on every attempt, when role runs
// on opencode (runner.opencode.models) or codex (runner.codex.models); ok is false for roles
// on other runners.
func (p *Pipeline) runnerModel(role runner.Role) (model, why string, ok bool) {
	switch kind := p.Cfg.Runner.KindFor(string(role)); kind {
	case "opencode":
		return p.Cfg.Runner.Opencode.Models[string(role)], fmt.Sprintf("opencode model for %s", role), true
	case "codex":
		return p.Cfg.Runner.Codex.Models[string(role)], fmt.Sprintf("codex model for %s", role), true
	}
	return "", "", false
}

// verifierModel picks the verifier's model for an implementer that ran on impl: its opencode
// or codex model when the verifier runs on one of them, else the implementer's tier raised to
// the verifier floor. A claude verifier of an opencode or codex implementer runs on the floor.
func (p *Pipeline) verifierModel(impl string) (model, why string) {
	if m, why, ok := p.runnerModel(runner.RoleVerifier); ok {
		return m, why
	}
	if kind := p.Cfg.Runner.KindFor(string(runner.RoleImplementer)); (kind == "opencode" || kind == "codex") && p.Cfg.Tier(impl) < 0 && p.Cfg.Roles.VerifierMin != "" {
		return p.Cfg.Roles.VerifierMin, "verifier floor " + p.Cfg.Roles.VerifierMin + " (implementer on " + kind + ")"
	}
	model = p.Cfg.VerifierModel(impl)
	if model != impl {
		return model, "verifier floor " + p.Cfg.Roles.VerifierMin
	}
	return model, "implementer tier"
}

// latestImplementerModel returns the model recorded for the task's latest implementer
// attempt that reached the API, or "" when none has one.
func (p *Pipeline) latestImplementerModel(ctx context.Context, taskID string) (string, error) {
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the attempts of %s: %w", taskID, err)
	}
	model, latest := "", -1
	for _, a := range attempts {
		if a.Role == store.RoleImplementer && a.Model != "" && a.Status != string(runner.StatusUnreachable) && a.N >= latest {
			model, latest = a.Model, a.N
		}
	}
	return model, nil
}
