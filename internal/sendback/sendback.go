// Package sendback sends a verified, published or blocked task back to its agent with findings: the
// operator's notes and, when asked, the confirmed comments of its pull request. Both the CLI
// (`mill review changes`) and the keeper use it.
package sendback

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// Finding sources Send writes.
const (
	SourceOperator  = "operator"
	SourcePRComment = "pr-comment"
)

// defaultReason is the status reason of a task that was sent back, unless Options.Reason says
// otherwise.
const defaultReason = "changes requested"

// Options says what to send back.
type Options struct {
	Store  *store.Store
	TaskID string
	// Notes are the operator's findings, one per note.
	Notes []string
	// Findings are recorded as they are, after those made from Notes. Not used with Comments.
	Findings []prompt.Finding
	// Reason is the status reason, also given when the goal is reopened; "" means "changes
	// requested". Not used with Comments.
	Reason string
	// Claimer, when set, says the caller already holds the task's claim: Send neither takes
	// nor releases one.
	Claimer *store.Claimer
	// EventKind, when set, is recorded with EventData in the same transaction as the
	// send-back. It cannot be combined with Comments.
	EventKind string
	EventData any
	// Comments sends every confirmed pull request comment of the task along with the notes.
	Comments bool
	// Origin is where the send-back came from: cli, dashboard, forge, or auto (mill itself,
	// which records no operator action for notes only).
	Origin string
	// Command names the mill subcommand, for the task claim and in warnings.
	Command string
	// RunLock is the repository's run lock file; Send probes it to say whether the running
	// scheduler takes the task up (Result.Next). "" skips the probe.
	RunLock string
	// Out receives warnings that do not stop the send-back (an unrecorded intervention, a
	// claim that could not be released).
	Out io.Writer
}

// Result is what Send did, for the caller to print.
type Result struct {
	// Task is the task as it was before it was sent back.
	Task store.Task
	// Findings is the number of findings recorded for the task.
	Findings int
	// SentComments holds the ids of the pull request comments that were sent.
	SentComments []string
	// Sent reports that the task is pending again with the findings recorded.
	Sent bool
	// ReopenedGoal is the goal Send reopened (set back to approved), "" when none was.
	ReopenedGoal string
	// GoalWas is the status of ReopenedGoal before it was reopened.
	GoalWas string
	// Next says how the task runs again: the running scheduler (pid) takes it up when its
	// scope covers the task, else the next `mill run`. Set once the task is sent back.
	Next string
}

// Send claims the task (unless Options.Claimer holds it), checks it can be sent back, records
// the findings, sends it back to pending, reopens its goal when the goal is done or landed and
// says in Result.Next how the task runs again. An error with Result.Sent set means the task was
// sent back but its goal could not be reopened or the run lock could not be probed.
func Send(ctx context.Context, o Options) (Result, error) {
	var res Result
	s, id := o.Store, o.TaskID
	if len(o.Notes) == 0 && len(o.Findings) == 0 && !o.Comments {
		return res, errors.New("nothing to send back: give at least one comment")
	}
	if o.EventKind != "" && o.Comments {
		return res, fmt.Errorf("an event (%s) cannot be recorded when sending pull request comments: send back without Comments or without EventKind", o.EventKind)
	}
	if o.Claimer == nil {
		c := store.NewClaimer(o.Command)
		if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
			return res, err
		}
		defer func() {
			// Release even when ctx was cancelled, or the claim would outlive the command.
			if err := s.ReleaseClaims(context.WithoutCancel(ctx), c, []string{id}); err != nil {
				fmt.Fprintf(o.Out, "mill %s: %v; the claim is dropped once this process exits\n", o.Command, err)
			}
		}()
	}
	t, err := SendBackable(ctx, s, id)
	if err != nil {
		return res, err
	}
	res.Task = t
	findings := make([]prompt.Finding, 0, len(o.Notes))
	for _, p := range o.Notes {
		findings = append(findings, prompt.Finding{Source: SourceOperator, Issue: p})
	}
	goalID, _ := store.SplitTaskID(id)
	reason := defaultReason
	if o.Comments {
		list, err := s.ListPRComments(ctx, id)
		if err != nil {
			return res, err
		}
		for _, pc := range list {
			if pc.State == store.PRCommentConfirmed {
				findings = append(findings, CommentFinding(pc))
			}
		}
		n, err := s.MaxAttemptN(ctx, id)
		if err != nil {
			return res, err
		}
		origin := o.Origin
		if origin == store.OpOriginAuto {
			origin = ""
		}
		ids, err := s.SendBackPRComments(ctx, id, n, findings, reason, origin)
		if err != nil {
			return res, err
		}
		res.SentComments = ids
	} else {
		findings = append(findings, o.Findings...)
		if o.Reason != "" {
			reason = o.Reason
		}
		if goalID != "" && o.Origin != store.OpOriginAuto {
			if err := s.RecordOperatorAction(ctx, goalID, store.OpSendBack, o.Origin, id, ""); err != nil {
				fmt.Fprintf(o.Out, "mill %s: the %s intervention was not recorded, the command still runs: %v; run `mill doctor` to check the store\n",
					o.Command, store.OpSendBack, err)
			}
		}
		n, err := s.MaxAttemptN(ctx, id)
		if err != nil {
			return res, err
		}
		if kind := o.EventKind; kind != "" {
			err = s.RequestChangesWithEvent(ctx, id, n, findings, reason, kind, o.EventData)
		} else {
			err = s.RequestChanges(ctx, id, n, findings, reason)
		}
		if err != nil {
			return res, err
		}
	}
	res.Sent = true
	res.Findings = len(findings)
	was, err := ReopenGoal(ctx, s, id, reason)
	if err != nil {
		return res, err
	}
	if was != "" {
		res.ReopenedGoal, res.GoalWas = goalID, was
	}
	var (
		pid  int
		sc   runlock.Scope
		held bool
	)
	if o.RunLock != "" {
		if pid, sc, held, err = runlock.Holder(o.RunLock); err != nil {
			res.Next = NextLine(id, 0, runlock.Scope{}, false)
			return res, fmt.Errorf("%s was sent back, but probing the run lock failed: %w; %s if no scheduler runs it", id, err, nextRun(id))
		}
	}
	res.Next = NextLine(id, pid, sc, held)
	return res, nil
}

// NextLine says how task id, sent back, runs again given the scheduler (pid, scope sc)
// holding the run lock, if held: a scheduler of every goal, of the task's goal or of the task
// itself picks it up while it runs; otherwise it runs on the next run.
func NextLine(id string, pid int, sc runlock.Scope, held bool) string {
	goalID, _ := store.SplitTaskID(id)
	switch {
	case !held:
		return "Next: " + nextRun(id) + "."
	case (sc.Goal == "" && sc.Task == "") || sc.Task == id || (goalID != "" && sc.Goal == goalID && sc.Task == ""):
		return fmt.Sprintf("Next: the running scheduler (pid %d) takes %s up; follow it with `mill watch`.", pid, id)
	case sc.Task != "":
		return fmt.Sprintf("Next: %s after that scheduler ends (pid %d, running task %s only).", nextRun(id), pid, sc.Task)
	}
	return fmt.Sprintf("Next: %s after that scheduler ends (pid %d, running goal %s only).", nextRun(id), pid, sc.Goal)
}

// nextRun is the command that runs task id again when no scheduler takes it up.
func nextRun(id string) string {
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		return fmt.Sprintf("`mill run %s`", goalID)
	}
	return "`mill task run --file <file> --retry`"
}

// CommentFinding is the finding of one pull request comment: "<path>:<line>: <body> (<url>)",
// without the location for a comment on the whole pull request.
func CommentFinding(c store.PRComment) prompt.Finding {
	issue := c.Body
	switch {
	case c.Path != "" && c.Line > 0:
		issue = fmt.Sprintf("%s:%d: %s", c.Path, c.Line, issue)
	case c.Path != "":
		issue = c.Path + ": " + issue
	}
	if c.URL != "" {
		issue += " (" + c.URL + ")"
	}
	return prompt.Finding{Source: SourcePRComment, Issue: issue}
}

// Reviewable returns task id when it is verified or published (see store.IsPublished), the states in which it can be
// reviewed; verb says what was refused in the error.
func Reviewable(ctx context.Context, s *store.Store, id, verb string) (store.Task, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return t, err
	}
	if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
		return t, fmt.Errorf("task %s is %s: only a verified or published task can be %s; see `mill task show %s`", id, t.Status, verb, id)
	}
	return t, nil
}

// SendBackable returns task id when it can be sent back for changes: it is verified, published
// (see store.IsPublished) or blocked. A rejected task, or one held by a rejected dependency,
// is refused with an error that says to reopen the rejected task: only that releases the holds.
func SendBackable(ctx context.Context, s *store.Store, id string) (store.Task, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return t, err
	}
	if t.Status != store.TaskVerified && !store.IsPublished(t.Status) && t.Status != store.TaskBlocked {
		return t, fmt.Errorf("task %s is %s: only a verified, published or blocked task can be sent back for changes; see `mill task show %s`", id, t.Status, id)
	}
	switch {
	case t.HeldBy == id:
		return t, fmt.Errorf("task %s was rejected: a rejected task is not sent back for changes; reopen it with `mill review reopen %s`", id, id)
	case t.HeldBy != "":
		return t, fmt.Errorf("task %s is on hold because its dependency %s was rejected: it is not sent back for changes; run `mill review reopen %s` to release it", id, t.HeldBy, t.HeldBy)
	}
	return t, nil
}

// ReopenGoal sets the goal of a task that was sent back to approved when the goal is done or
// landed, so `mill run <goal>` accepts it again, and returns the status the goal had; it
// returns "" when it left the goal alone. Tasks without a goal are left alone.
func ReopenGoal(ctx context.Context, s *store.Store, taskID, why string) (string, error) {
	goalID, _ := store.SplitTaskID(taskID)
	if goalID == "" {
		return "", nil
	}
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return "", fmt.Errorf("%s was sent back but its goal cannot be loaded: %w; run `mill goal show %s`", taskID, err, goalID)
	}
	if g.Status != store.GoalDone && g.Status != store.GoalLanded {
		return "", nil
	}
	r := fmt.Sprintf("reopened because %s was sent back (%s)", taskID, why)
	if err := s.SetGoalStatus(ctx, goalID, store.GoalApproved, r); err != nil {
		return "", fmt.Errorf("%s was sent back but goal %s could not be reopened: %w; run `mill plan approve %s`", taskID, goalID, err, goalID)
	}
	return g.Status, nil
}
