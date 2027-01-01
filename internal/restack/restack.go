// Package restack moves one task branch onto a new base: it replays the net change of the
// task's own commits (gitx.SquashOwn, then a rebase with rerere), runs the resolver agent at
// most once on a stop, and checks a resolution with the caller's gate and the verifier. Any
// failure puts the branch back at its old head and blocks the task as a restack block, so a
// later keep or retry tries again; a resolution the verifier rejects (verdict fail) instead
// sends the task back to its implementer with the verifier's findings (sendback.Send).
//
// Without a pipeline (Options.Pipeline nil) no agent runs: a stop that rerere did not resolve
// is a failure, and a move never runs the gate or the verifier. With Options.ReturnConflict a
// failure still restores the branch, but the task is left as it is and the Result carries the
// failed step's files and the reason instead.
//
// A move says what it is doing through the move phase of the task's claim
// (store.SetMovePhase) and clears it when it returns.
package restack

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack/restore"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Options configure Move.
type Options struct {
	// Pipeline runs the resolver and the verifier. Nil means no agent runs: a conflict rerere
	// did not resolve fails the move, and the gate and the verifier never run.
	Pipeline *pipeline.Pipeline
	Store    *store.Store
	Cfg      config.Config
	Claims   *claimwork.Worker
	// Origin is recorded on the resolver and verifier attempts: store.OriginResolve or
	// store.OriginKeepResolve.
	Origin string
	// Verify runs the gate and the verifier after an agent resolution.
	Verify bool
	// ReturnConflict leaves the task's status and reason alone when a step of the move fails:
	// the branch is restored as usual and Move returns the failed step's files in
	// Result.Conflict and the block reason in Result.Reason, with Blocked false.
	ReturnConflict bool
	// Gate runs the caller's gate of t at br's head.
	Gate func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error)
	// Now is the clock of a move; nil means time.Now.
	Now func() time.Time
}

// now returns the move's clock.
func (o Options) now() func() time.Time {
	if o.Now != nil {
		return o.Now
	}
	return time.Now
}

// Target is where Move moves the branch.
type Target struct {
	Onto, OntoSHA string
	// Landed means Onto is the base branch the task's landed dependency went into.
	Landed bool
}

// Result is how a move ended.
type Result struct {
	Old, New store.Branch
	OldStart string
	Agent    bool // the resolver agent resolved the stop
	Rerere   int  // stops rerere resolved
	Blocked  bool // also when the gate of a resolution was flaky: New is then the moved branch
	// SentBack (with Blocked) means the verifier rejected the resolution: the branch is at its
	// old head and the task was sent back to its implementer, pending with the verifier's
	// findings. The caller leaves the task alone.
	SentBack bool
	Reason   string // why the task was blocked, or with Options.ReturnConflict why the move failed
	// Conflict names the files of the failed step when Options.ReturnConflict is set and the
	// move failed (non-nil, possibly empty, exactly then); the branch is then at its old head
	// and the task is untouched.
	Conflict []string
	// BudgetRef is the task or goal whose budget did not cover the resolver or the verifier,
	// when that is why the move failed.
	BudgetRef string
	UpToDate  bool // the branch already contained the onto commit; nothing changed
}

// staleIndexLockAge is how old an index.lock in a task worktree must be before a move removes
// it as left behind by a crashed git; a younger one may belong to a running git.
const staleIndexLockAge = time.Minute

// Failure is a failed step of a move, which blocks the task.
type Failure struct {
	Step   string   // what failed: "the resolver", "the gate", "the verifier", ...
	Files  []string // the files of the step, when it names any
	Detail string
	// BudgetRef is the task or goal whose budget did not cover the step's agent, when that is
	// why it failed.
	BudgetRef string
	// Rejected is set when the verifier returned verdict fail: the task is sent back instead
	// of blocked.
	Rejected *prompt.VerifierOutput
}

// Move moves branch br of task t onto tg. A conflict is resolved at most once by the resolver
// agent; any failure restores the branch to its old head and blocks the task
// (claimwork.BlockRestack), except a resolution the verifier rejects, which sends the task
// back to its implementer (Result.SentBack). A resolution whose gate was flaky and that the verifier passed
// stays, and the task is held (claimwork.Hold). A returned error means mill itself failed.
func Move(ctx context.Context, o Options, t store.Task, br store.Branch, tg Target) (res Result, err error) {
	defer func() {
		if perr := setPhase(context.WithoutCancel(ctx), o, t.ID, ""); perr != nil {
			err = errors.Join(err, perr)
		}
	}()
	res = Result{Old: br, New: br}
	if br.HeadSHA != "" && tg.OntoSHA != "" {
		in, err := gitx.IsAncestor(ctx, br.Worktree, tg.OntoSHA, br.HeadSHA)
		if err != nil {
			return res, fmt.Errorf("%s: check whether %s already contains %s (%s): %w", t.ID, br.Name, tg.Onto, strx.Short(tg.OntoSHA), err)
		}
		if in {
			res.UpToDate = true
			return res, nil
		}
	}
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	oldBase := br.BaseSHA
	if oldBase == "" {
		oldBase = oldStart
	}
	res.OldStart = oldStart

	var fail *Failure
	var preflightBlocked bool
	body := func(lctx context.Context) error {
		ok, err := o.Claims.Preflight(lctx, t, br, tg.Onto)
		if err != nil {
			return err
		}
		if !ok {
			preflightBlocked = true
			return nil
		}
		if err := setPhase(lctx, o, t.ID, store.MovePhaseRebasing(tg.Onto)); err != nil {
			return err
		}
		fail, err = rebase(lctx, o, t, br, tg, oldStart, oldBase, &res)
		if err != nil {
			// Never leave a rebase in progress behind a mill failure: put the branch back first,
			// even when ctx was cancelled.
			if rerr := RestoreLocked(context.WithoutCancel(lctx), o.Store, br); rerr != nil {
				return errors.Join(err, fmt.Errorf("%s: the branch could not be restored after the failed move: %w", t.ID, rerr))
			}
			return err
		}
		if fail != nil {
			if err := RestoreLocked(context.WithoutCancel(lctx), o.Store, br); err != nil {
				return fmt.Errorf("%s: moving onto %s failed (%s: %s) and the branch could not be restored: %w", t.ID, tg.Onto, fail.Step, fail.Detail, err)
			}
		}
		return nil
	}
	if err := claimwork.LockWorktree(ctx, br.Worktree, br.Name, body); err != nil {
		return res, fmt.Errorf("restack %s onto %s: %w", t.ID, tg.Onto, err)
	}
	if preflightBlocked {
		cur, err := o.Store.GetTask(ctx, t.ID)
		if err != nil {
			return res, fmt.Errorf("%s: read the reason its restack was blocked: %w", t.ID, err)
		}
		res.Blocked, res.Reason = true, cur.Reason
		return res, nil
	}
	if fail != nil {
		return block(ctx, o, t, tg, *fail, res)
	}

	// Record the new head, exactly as sync records a restack.
	old := br
	if tg.Landed {
		br.Base = o.Cfg.BaseBranch
	}
	br.BaseSHA, br.StartSHA, br.HeadSHA = tg.OntoSHA, tg.OntoSHA, res.New.HeadSHA
	if err := o.Store.SetBranchHead(ctx, br); err != nil {
		rerr := Restore(ctx, o.Store, old)
		return res, errors.Join(fmt.Errorf("%s was restacked to %s but recording it failed: %w; reset %s to %s by hand or record the new head",
			t.ID, strx.Short(br.HeadSHA), err, br.Name, strx.Short(old.HeadSHA)), rerr)
	}
	res.New = br
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := o.Store.AppendEvent(ctx, "task-restacked", goalID, t.ID,
		map[string]string{"onto": tg.Onto, "onto_sha": tg.OntoSHA, "old_start": oldStart, "new_start": br.StartSHA, "old_head": old.HeadSHA, "new_head": br.HeadSHA}); err != nil {
		return res, fmt.Errorf("%s: record its restack onto %s: %w", t.ID, tg.Onto, err)
	}
	o.Claims.Logf("%s: restacked onto %s (%s), head %s -> %s", t.ID, tg.Onto, strx.Short(tg.OntoSHA), strx.Short(old.HeadSHA), strx.Short(br.HeadSHA))

	if !res.Agent || !o.Verify || o.Pipeline == nil {
		return res, nil
	}
	// The agent changed code: the gate and the verifier check it, without the move's lock.
	f, flaky, err := Check(ctx, o, t, br)
	if err != nil || f != nil {
		if err != nil {
			return res, err
		}
		if err := Restore(ctx, o.Store, old); err != nil {
			return res, fmt.Errorf("%s: the resolution onto %s failed its check (%s: %s) and the branch could not be restored: %w", t.ID, tg.Onto, f.Step, f.Detail, err)
		}
		res.New = old
		if f.Rejected != nil && !o.ReturnConflict {
			return SendBack(ctx, o, t, tg, *f.Rejected, res)
		}
		return block(ctx, o, t, tg, *f, res)
	}
	if flaky != nil {
		// The resolution stands; only its flaky gate holds the task.
		if err := o.Claims.Hold(ctx, t, flaky); err != nil {
			return res, err
		}
		res.Blocked, res.Reason = true, flaky.Reason
		return res, nil
	}
	br.GateSHA = br.HeadSHA
	if err := o.Store.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
		return res, fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(br.HeadSHA), err)
	}
	res.New = br
	return res, nil
}

// setPhase records phase as the move phase of task id; "" clears it.
func setPhase(ctx context.Context, o Options, id, phase string) error {
	if err := o.Store.SetMovePhase(ctx, id, phase, ""); err != nil {
		return fmt.Errorf("%s: record move phase %q on its claim: %w", id, phase, err)
	}
	return nil
}

// rebase squashes the task's own commits and rebases them onto tg, running the resolver on
// the first stop. ctx holds the worktree. On success it sets res.New.HeadSHA, res.Agent and
// res.Rerere; a failed step is returned for the caller to restore and block.
func rebase(ctx context.Context, o Options, t store.Task, br store.Branch, tg Target, oldStart, oldBase string, res *Result) (*Failure, error) {
	wt := br.Worktree
	if _, err := gitx.ClearStaleIndexLock(ctx, wt, staleIndexLockAge, o.now(), func(format string, a ...any) {
		o.Claims.Logf("%s: %s", t.ID, fmt.Sprintf(format, a...))
	}); err != nil {
		return &Failure{Step: "clearing a stale index.lock", Detail: err.Error()}, nil
	}
	if _, _, err := gitx.SquashOwn(ctx, wt, t.ID, oldStart); err != nil {
		return &Failure{Step: "squashing the own commits", Detail: err.Error()}, nil
	}
	st, err := gitx.RebaseStart(ctx, wt, tg.OntoSHA, oldStart, true)
	if err != nil {
		return &Failure{Step: "the rebase", Detail: err.Error()}, nil
	}
	res.Rerere = st.RerereResolved
	if !st.Done {
		files := st.Files
		if o.Pipeline == nil {
			return &Failure{Step: "the rebase", Files: files, Detail: "conflicts rerere did not resolve; no resolver runs"}, nil
		}
		o.Claims.Logf("%s: stopped at %s on conflicts in %s; running the resolver", t.ID, strx.Short(st.Stopped), strings.Join(files, ", "))
		if err := setPhase(ctx, o, t.ID, store.MovePhaseResolving(files)); err != nil {
			return nil, err
		}
		f, err := resolve(ctx, o, t, wt, tg, oldBase, files)
		if err != nil || f != nil {
			return f, err
		}
		res.Agent = true
		if st, err = gitx.RebaseContinue(ctx, wt, files, true); err != nil {
			return &Failure{Step: "continuing the rebase", Files: files, Detail: err.Error()}, nil
		}
		res.Rerere += st.RerereResolved
		if !st.Done {
			return &Failure{Step: "continuing the rebase", Files: st.Files,
				Detail: fmt.Sprintf("a second conflict in the same move stopped at %s in %s; the resolver runs once per move",
					strx.Short(st.Stopped), strings.Join(st.Files, ", "))}, nil
		}
	}
	res.New.HeadSHA = st.Head
	return nil, nil
}

// resolve runs the resolver once on the conflicted files in wt and checks no conflict markers
// are left.
func resolve(ctx context.Context, o Options, t store.Task, wt string, tg Target, oldBase string, files []string) (*Failure, error) {
	sums, err := gitx.CommitSummaries(ctx, wt, oldBase, tg.OntoSHA)
	if err != nil {
		return &Failure{Step: "reading the base commits", Files: files, Detail: err.Error()}, nil
	}
	in := prompt.ResolverInput{Task: t.Spec, Onto: tg.Onto, NarrowCheck: o.Cfg.NarrowCheck, VerifyHint: o.Cfg.VerifyHint}
	for _, c := range sums {
		in.BaseCommits = append(in.BaseCommits, prompt.BaseCommit{SHA: c.SHA, Subject: c.Subject, Trailers: strings.Join(c.Trailers, "\n")})
	}
	for _, f := range files {
		h, err := gitx.ConflictHunks(ctx, wt, f)
		if err != nil {
			return &Failure{Step: "reading the conflicts", Files: files, Detail: err.Error()}, nil
		}
		in.Conflicts = append(in.Conflicts, prompt.ConflictFile{Path: f, Hunks: h})
	}
	out, err := o.Pipeline.Resolve(pipeline.WithAttemptOrigin(ctx, o.Origin), t.ID, in, wt)
	if err != nil {
		return nil, fmt.Errorf("%s: run the resolver on the conflicts in %s: %w", t.ID, strings.Join(files, ", "), err)
	}
	if out.Stop != "" {
		return &Failure{Step: "the resolver", Files: files, Detail: "it stopped: " + out.Stop, BudgetRef: out.BudgetRef}, nil
	}
	if out.Reason != "" {
		return &Failure{Step: "the resolver", Files: files, Detail: out.Reason}, nil
	}
	left, err := gitx.HasConflictMarkers(ctx, wt, files)
	if err != nil {
		return &Failure{Step: "checking the resolution", Files: files, Detail: err.Error()}, nil
	}
	if len(left) > 0 {
		return &Failure{Step: "the resolver", Files: left, Detail: "conflict markers are left (the resolver said: " + strx.OneLine(out.Output.Summary) + ")"}, nil
	}
	return nil, nil
}

// Check runs the caller's gate at br's head, then the verifier. flaky is set when
// the gate was flaky and nothing failed.
func Check(ctx context.Context, o Options, t store.Task, br store.Branch) (f *Failure, flaky *publish.FlakyGateError, err error) {
	if err := o.Claims.Activity(ctx, t.ID, "waiting for gate"); err != nil {
		return nil, nil, err
	}
	if err := setPhase(ctx, o, t.ID, store.MovePhaseGating); err != nil {
		return nil, nil, err
	}
	g, err := o.Gate(ctx, t, br)
	if err != nil && !errors.As(err, &flaky) {
		return &Failure{Step: "the gate", Detail: err.Error()}, nil, nil
	}
	if flaky == nil && !g.Passed {
		return &Failure{Step: "the gate", Detail: "it failed after the resolution:\n" + publish.FailedCommands(g)}, nil, nil
	}
	if err := o.Claims.Activity(ctx, t.ID, "verify"); err != nil {
		return nil, nil, err
	}
	if err := setPhase(ctx, o, t.ID, store.MovePhaseVerifying); err != nil {
		return nil, nil, err
	}
	v, stop, err := o.Pipeline.VerifyHead(pipeline.WithAttemptOrigin(ctx, o.Origin), t.ID)
	if err != nil {
		return &Failure{Step: "the verifier", Detail: err.Error()}, nil, nil
	}
	if stop.Reason != "" {
		return &Failure{Step: "the verifier", Detail: "it stopped: " + stop.Reason, BudgetRef: stop.BudgetRef}, nil, nil
	}
	if v.Verdict != "pass" {
		f := &Failure{Step: "the verifier", Detail: fmt.Sprintf("verdict %s: %s", v.Verdict, strx.OneLine(v.Summary))}
		if v.Verdict == "fail" {
			f.Rejected = &v
		}
		return f, nil, nil
	}
	return nil, flaky, nil
}

// block blocks t as a restack block because step f of the move onto tg failed, recording the
// budget that clears it when one stopped f. With o.ReturnConflict it leaves t alone and returns
// f's files, the reason and the budget in res.
func block(ctx context.Context, o Options, t store.Task, tg Target, f Failure, res Result) (Result, error) {
	who := o.Claims.Who
	if who == "" {
		who = "restack"
	}
	where := ""
	if len(f.Files) > 0 {
		where = " in " + strings.Join(f.Files, ", ")
	}
	reason := fmt.Sprintf("%s: moving onto %s (%s) failed at %s%s: %s; the branch is unchanged; run `mill keep` or `mill run --retry-blocked` to try again",
		who, tg.Onto, strx.Short(tg.OntoSHA), f.Step, where, f.Detail)
	res.BudgetRef = f.BudgetRef
	if o.ReturnConflict {
		res.Conflict, res.Reason = f.Files, reason
		if res.Conflict == nil {
			res.Conflict = []string{}
		}
		return res, nil
	}
	if err := o.Claims.BlockRestack(ctx, t, reason); err != nil {
		return res, err
	}
	if f.BudgetRef != "" {
		if err := o.Claims.RecordBudget(ctx, t, f.BudgetRef); err != nil {
			return res, err
		}
	}
	res.Blocked, res.Reason = true, reason
	return res, nil
}

// SendBack sends t back to its implementer because the verifier rejected (v) the resolution
// of the move onto tg; the branch is already back at its old head. The caller holds t's
// claim. It works as a CI send-back does: the verifier's findings plus one naming the move.
func SendBack(ctx context.Context, o Options, t store.Task, tg Target, v prompt.VerifierOutput, res Result) (Result, error) {
	who := o.Claims.Who
	if who == "" {
		who = "restack"
	}
	summary := strx.OneLine(v.Summary)
	findings := make([]prompt.Finding, 0, len(v.Findings)+1)
	for _, f := range v.Findings {
		f.Source = "verifier"
		findings = append(findings, f)
	}
	findings = append(findings, prompt.Finding{Source: "verifier",
		Issue: fmt.Sprintf("rebasing onto %s at %s: %s", tg.Onto, strx.Short(tg.OntoSHA), summary)})
	reason := fmt.Sprintf("the verifier rejected the rebase onto %s: %s", tg.Onto, summary)
	out := o.Claims.Out
	if out == nil {
		out = io.Discard
	}
	sb, err := sendback.Send(ctx, sendback.Options{Store: o.Store, TaskID: t.ID, Findings: findings, Reason: reason,
		Claimer: &o.Claims.Claimer, Origin: store.OpOriginAuto, Command: who, Out: out})
	if sb.Sent {
		o.Claims.Logf("%s: the verifier rejected the rebase onto %s; sent back to its implementer", t.ID, tg.Onto)
	}
	if err != nil {
		return res, fmt.Errorf("%s: the verifier rejected the rebase onto %s (%s) and the branch is unchanged, but sending the task back failed: %w", t.ID, tg.Onto, summary, err)
	}
	res.Blocked, res.SentBack, res.Reason = true, true, "sent back to its implementer: "+reason
	return res, nil
}

// Restore puts the branch back at old's head, holding its worktree (re-entering a lock ctx
// already holds); see RestoreLocked.
func Restore(ctx context.Context, s *store.Store, old store.Branch) error {
	locked := false
	err := claimwork.LockWorktree(ctx, old.Worktree, old.Name, func(ctx context.Context) error {
		locked = true
		return RestoreLocked(ctx, s, old)
	})
	if err != nil && !locked {
		return fmt.Errorf("restore %s: %w", old.Name, err)
	}
	return err
}

// RestoreLocked aborts a rebase in progress, resets a finished one to old's head, records old
// and checks the worktree is a clean checkout of the branch. ctx holds the worktree; callers
// restoring after a failure pass context.WithoutCancel so a cancel does not stop the restore.
func RestoreLocked(ctx context.Context, s *store.Store, old store.Branch) error {
	return restore.Locked(ctx, old, restore.Options{Store: s})
}
