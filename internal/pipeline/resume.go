package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// resume runs the verify step of attempt n (the task's latest) when the task was blocked in
// verify, or paused by its verifier's auth error, after its gate passed and nothing changed
// since: no implementer and no gate run.
// resumed is false when the run must start a new implementer attempt as usual. Otherwise done
// means the run ends with out or err, and findings are the verifier's for the next attempt.
func (p *Pipeline) resume(ctx context.Context, t store.Task, br store.Branch, startSHA string, n int, limits budget.Limits, out Outcome) (_ Outcome, findings []prompt.Finding, resumed, done bool, err error) {
	g, ok, err := p.resumeGate(ctx, t, br, n)
	if err != nil || !ok {
		return out, nil, false, false, err
	}
	p.logf("%s a%d resuming at the verifier (gate passed at %s)", t.ID, n, strx.ShortN(br.GateSHA, 10))
	outside, err := p.outsideOwns(ctx, t, br.Worktree, startSHA, n)
	if err != nil {
		return out, nil, true, true, err
	}
	implModel, why, err := p.attemptImplementerModel(ctx, t, n)
	if err != nil {
		return out, nil, true, true, err
	}
	if implModel == "" {
		out, err = p.block(ctx, t.ID, store.PhaseVerify, why, out, nil)
		return out, nil, true, true, err
	}
	// A verifier of attempt n that ended without a verdict left a finished row: it runs again
	// as the next attempt number.
	vn := n
	finished, err := p.verifierFinished(ctx, t.ID, n)
	if err != nil {
		return out, nil, true, true, err
	}
	if finished {
		vn = n + 1
	}
	logDir := filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", vn))
	out, findings, done, err = p.verify(ctx, t, &verifyStep{
		n: vn, br: br, startSHA: startSHA, logDir: logDir, gate: g, outside: outside,
		implModel: implModel, limits: limits,
	}, out)
	return out, findings, true, done, err
}

// verifierFinished reports whether attempt n of the task has a verifier row that ended with
// status ok, error or unreachable: one whose run gave no verdict, which cannot be started again.
func (p *Pipeline) verifierFinished(ctx context.Context, taskID string, n int) (bool, error) {
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the attempts of %s to decide where to resume: %w", taskID, err)
	}
	for _, a := range attempts {
		if a.N == n && a.Role == string(runner.RoleVerifier) && (a.Status == string(runner.StatusOK) || a.Status == string(runner.StatusError) || a.Status == string(runner.StatusUnreachable)) {
			return true, nil
		}
	}
	return false, nil
}

// resumeGate decides whether attempt n of t resumes at the verifier, and returns the passed
// gate result recorded for that attempt at the branch head. It resumes only when the task
// was last blocked in verify or the verifier of attempt n ended in an auth error, the gate
// passed on the recorded head, the worktree is at that head with no uncommitted changes, and
// the passed gate is in the event log.
func (p *Pipeline) resumeGate(ctx context.Context, t store.Task, br store.Branch, n int) (gate.Result, bool, error) {
	if n <= 0 || br.GateSHA == "" || br.GateSHA != br.HeadSHA {
		return gate.Result{}, false, nil
	}
	stopped, err := p.stoppedInVerify(ctx, t.ID, n)
	if err != nil || !stopped {
		return gate.Result{}, false, err
	}
	clean, err := cleanAtHead(ctx, br)
	if err != nil || !clean {
		return gate.Result{}, false, err
	}
	return p.recordedGate(ctx, t.ID, n, br.HeadSHA)
}

// cleanAtHead reports whether br's worktree is at br.HeadSHA with no uncommitted changes.
func cleanAtHead(ctx context.Context, br store.Branch) (bool, error) {
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return false, fmt.Errorf("read the head of %s in %s to decide whether to resume: %w", br.Name, br.Worktree, err)
	}
	if head != br.HeadSHA {
		return false, nil
	}
	changed, err := gitx.HasChanges(ctx, br.Worktree)
	if err != nil {
		return false, fmt.Errorf("check %s for uncommitted changes to decide whether to resume: %w", br.Worktree, err)
	}
	return !changed, nil
}

// resumeMergeCheck runs the merge check of attempt n (the task's latest), then marks the task
// verified as verified does, when the task was last blocked in the merge-check phase, its gate
// passed on the recorded head, the worktree is clean at that head, and the verifier of attempt
// n passed that head: no implementer, gate or verifier runs. done is false when the run
// continues as usual; otherwise it ends with out or err.
func (p *Pipeline) resumeMergeCheck(ctx context.Context, t store.Task, br store.Branch, startSHA string, n int, out Outcome) (_ Outcome, done bool, err error) {
	if n <= 0 || br.GateSHA == "" || br.GateSHA != br.HeadSHA {
		return out, false, nil
	}
	phase, _, err := p.Store.LastBlockedPhase(ctx, t.ID)
	if err != nil || phase != store.PhaseMergeCheck {
		return out, false, err
	}
	clean, err := cleanAtHead(ctx, br)
	if err != nil || !clean {
		return out, false, err
	}
	passed, err := p.recordedPass(ctx, t.ID, n, br.HeadSHA)
	if err != nil || !passed {
		return out, false, err
	}
	p.logf("%s a%d resuming at the merge check (verifier passed at %s)", t.ID, n, strx.ShortN(br.HeadSHA, 10))
	out, err = p.verified(ctx, t, verifyStep{n: n, br: br, startSHA: startSHA}, out)
	return out, true, err
}

// recordedPass reports whether the last task-verdict event of attempt n at head is a pass.
func (p *Pipeline) recordedPass(ctx context.Context, taskID string, n int, head string) (bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-verdict" {
			continue
		}
		var d struct {
			Attempt int                   `json:"attempt"`
			Head    string                `json:"head"`
			Verdict prompt.VerifierOutput `json:"verdict"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return false, fmt.Errorf("read the verdict event %d of %s: %w", evs[i].Seq, taskID, err)
		}
		if d.Attempt != n || d.Head != head {
			continue
		}
		return d.Verdict.Verdict == "pass", nil
	}
	return false, nil
}

// stoppedInVerify reports whether the task was last blocked in verify, or the verifier of
// attempt n ended in an auth error: that returns the task to pending, not blocked.
func (p *Pipeline) stoppedInVerify(ctx context.Context, taskID string, n int) (bool, error) {
	phase, _, err := p.Store.LastBlockedPhase(ctx, taskID)
	if err != nil {
		return false, err
	}
	if phase == store.PhaseVerify {
		return true, nil
	}
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the attempts of %s to decide whether to resume: %w", taskID, err)
	}
	for _, a := range attempts {
		if a.N == n && a.Role == string(runner.RoleVerifier) && a.Status == string(runner.StatusAuth) {
			return true, nil
		}
	}
	return false, nil
}

// recordedGate returns the result of the last task-gate event at head of attempt n or an
// earlier one, ok only when that gate passed. An earlier one counts because verifier re-runs
// after a run without a verdict take attempt numbers of their own and run no gate.
func (p *Pipeline) recordedGate(ctx context.Context, taskID string, n int, head string) (gate.Result, bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return gate.Result{}, false, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-gate" {
			continue
		}
		var d struct {
			Attempt int             `json:"attempt"`
			Head    string          `json:"head"`
			Result  json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return gate.Result{}, false, fmt.Errorf("read the gate event %d of %s: %w", evs[i].Seq, taskID, err)
		}
		if d.Attempt > n || d.Head != head {
			continue
		}
		var g gate.Result
		if err := json.Unmarshal(d.Result, &g); err != nil {
			return gate.Result{}, false, fmt.Errorf("read the gate result in event %d of %s: %w", evs[i].Seq, taskID, err)
		}
		return g, g.Passed, nil
	}
	return gate.Result{}, false, nil
}

// previousNotesMax bounds the notes passed from one attempt to the next, in bytes.
const previousNotesMax = 4096

// previousNotes is the last assistant text of the task's latest implementer attempt when that
// attempt ended without a result: timed out, cancelled, abandoned, an expired login, or an
// error with no output. It is "" otherwise, and when the attempt's raw stream holds no text.
func (p *Pipeline) previousNotes(ctx context.Context, taskID string) (string, error) {
	attempts, err := p.Store.Attempts(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the attempts of %s: %w", taskID, err)
	}
	for i := len(attempts) - 1; i >= 0; i-- {
		a := attempts[i]
		// The running one is the attempt the notes are for.
		if a.Role != store.RoleImplementer || a.Status == store.AttemptRunning {
			continue
		}
		switch a.Status {
		case "timeout", string(runner.StatusCancelled), store.AttemptAbandoned, string(runner.StatusAuth):
		case string(runner.StatusError):
			if a.OutputPath != "" {
				return "", nil
			}
		default:
			return "", nil
		}
		return runner.LastAssistantText(a.LogPath, previousNotesMax), nil
	}
	return "", nil
}

// attemptImplementerModel is the model recorded for the latest implementer up to
// attempt n (verifier re-runs take attempt numbers without one) that reached the API, or, when
// none was recorded,
// the model the implementer of attempt n would run on.
func (p *Pipeline) attemptImplementerModel(ctx context.Context, t store.Task, n int) (model, why string, err error) {
	attempts, err := p.Store.Attempts(ctx, t.ID)
	if err != nil {
		return "", "", fmt.Errorf("read the attempts of %s: %w", t.ID, err)
	}
	for _, a := range attempts {
		if a.N <= n && a.Role == store.RoleImplementer && a.Model != "" && a.Status != string(runner.StatusUnreachable) {
			model = a.Model
		}
	}
	if model != "" {
		return model, "", nil
	}
	return p.implementerModel(ctx, t, n)
}
