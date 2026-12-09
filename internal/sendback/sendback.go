// Package sendback sends a verified or published task back to its agent with findings: the
// operator's notes and, when asked, the confirmed comments of its pull request. Both the CLI
// (`mill review changes`) and the keeper use it.
package sendback

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

// Finding sources Send writes.
const (
	SourceOperator  = "operator"
	SourcePRComment = "pr-comment"
)

// reason is the status reason of a task that was sent back.
const reason = "changes requested"

// Options says what to send back.
type Options struct {
	Store  *store.Store
	TaskID string
	// Notes are the operator's findings, one per note.
	Notes []string
	// Comments sends every confirmed pull request comment of the task along with the notes.
	Comments bool
	// Origin is where the send-back came from: cli, dashboard, forge, or auto (mill itself,
	// which records no operator action for notes only).
	Origin string
	// Command names the mill subcommand, for the task claim and in warnings.
	Command string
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
}

// Send claims the task, checks it can be sent back, records the findings, sends it back to
// pending and reopens its goal when the goal is done or landed. An error with Result.Sent set
// means the task was sent back but its goal could not be reopened.
func Send(ctx context.Context, o Options) (Result, error) {
	var res Result
	s, id := o.Store, o.TaskID
	if len(o.Notes) == 0 && !o.Comments {
		return res, errors.New("nothing to send back: give at least one comment")
	}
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
	t, err := Reviewable(ctx, s, id, "sent back for changes")
	if err != nil {
		return res, err
	}
	res.Task = t
	findings := make([]prompt.Finding, 0, len(o.Notes))
	for _, p := range o.Notes {
		findings = append(findings, prompt.Finding{Source: SourceOperator, Issue: p})
	}
	goalID, _ := store.SplitTaskID(id)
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
		if err := s.RequestChanges(ctx, id, n, findings, reason); err != nil {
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
	return res, nil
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

// Reviewable returns task id when it is verified or published, the states in which it can be
// reviewed; verb says what was refused in the error.
func Reviewable(ctx context.Context, s *store.Store, id, verb string) (store.Task, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return t, err
	}
	if t.Status != store.TaskVerified && t.Status != store.TaskPublished {
		return t, fmt.Errorf("task %s is %s: only a verified or published task can be %s; see `mill task show %s`", id, t.Status, verb, id)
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
