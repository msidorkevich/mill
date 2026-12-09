// Package prcomments polls the comments on the pull requests of published tasks through the
// status hook, stores them and sends a task back to its agent once it has confirmed comments.
// New comments nobody confirmed are only stored: mill never acts on them.
package prcomments

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waves"
)

// The events Poll reads and records.
const (
	SeenEvent        = "pr-comments-seen"
	UnsupportedEvent = "pr-comments-unsupported"
)

// command is the mill command Poll claims tasks for when it sends them back.
const command = "keep"

// Options configure Poll.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	Root  string // the repository root the hook runs in
	Goal  string // when set, only tasks of this goal are polled
	// Out gets one line per send-back and the unsupported notice; Stderr gets hook and
	// send-back failures.
	Out, Stderr io.Writer
	// Now is the clock. Defaults to time.Now. Event times come from the store's clock, so
	// tests give both the same clock.
	Now func() time.Time
}

// Sent is a task Poll sent back with its confirmed pull request comments.
type Sent struct {
	TaskID   string   `json:"task_id"`
	Comments []string `json:"comments"`
}

// Poll asks the status hook for the pull request comments of every published task (of o.Goal
// when set) whose last query, recorded by its newest pr-comments-seen event, is at least
// o.Cfg.StatusInterval old, and stores them. A hook that does not answer pr-comments is
// recorded and reported once per status command; later passes skip the query silently until
// the command changes. A failing hook is reported on o.Stderr and Poll goes on with the next
// task. Every published task with confirmed comments is then sent back with them.
func Poll(ctx context.Context, o Options) ([]Sent, error) {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	out, stderr := o.Out, o.Stderr
	if out == nil {
		out = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	ids, err := publishedTasks(ctx, o.Store, o.Goal)
	if err != nil {
		return nil, err
	}
	query := hook.ForgeQueries(o.Cfg)
	runner := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Root, Stderr: o.Stderr, Now: now}
	var sent []Sent
	for _, id := range ids {
		if query {
			recorded, err := unsupportedRecorded(ctx, o.Store, id, o.Cfg.Status)
			if err != nil {
				return sent, err
			}
			query = !recorded
		}
		if query {
			due, err := Due(ctx, o.Store, id, now(), o.Cfg.StatusInterval.Duration)
			if err != nil {
				return sent, err
			}
			if due {
				supported, err := syncTask(ctx, o, runner, id, stderr)
				if err != nil {
					return sent, err
				}
				if !supported {
					goalID, _ := store.SplitTaskID(id)
					if _, err := o.Store.AppendEvent(ctx, "pr-comments-unsupported", goalID, "",
						store.PRCommentsUnsupportedData{Command: o.Cfg.Status}); err != nil {
						return sent, fmt.Errorf("record that the status hook does not answer pr-comments: %w", err)
					}
					fmt.Fprintf(out, "PR comments: the status hook (%s) does not answer pr-comments; mill does not poll PR comments until the status command changes\n", o.Cfg.Status)
					query = false
				}
			}
		}
		s, ok, err := sendConfirmed(ctx, o.Store, id, out, stderr)
		if err != nil {
			return sent, err
		}
		if ok {
			sent = append(sent, s)
		}
	}
	return sent, nil
}

// Due reports whether the comments of taskID should be queried at now: no pr-comments-seen
// event is recorded for it or the newest is at least interval old.
func Due(ctx context.Context, s *store.Store, taskID string, now time.Time, interval time.Duration) (bool, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s for its last PR comments query: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == SeenEvent {
			return now.Sub(evs[i].At) >= interval, nil
		}
	}
	return true, nil
}

// unsupportedRecorded reports whether the status command was recorded as not answering
// pr-comments in the repository of taskID's goal.
func unsupportedRecorded(ctx context.Context, s *store.Store, taskID, cmd string) (bool, error) {
	goalID, _ := store.SplitTaskID(taskID)
	if goalID == "" {
		return false, nil
	}
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return false, fmt.Errorf("load goal %s to poll the PR comments of %s: %w", goalID, taskID, err)
	}
	return s.PRCommentsUnsupportedRecorded(ctx, g.Repo.Root, cmd), nil
}

// syncTask queries and stores the comments of taskID, recording the query as a
// pr-comments-seen event. It reports false when the hook does not answer pr-comments; a hook
// that fails otherwise is reported on stderr and changes nothing.
func syncTask(ctx context.Context, o Options, r hook.Runner, id string, stderr io.Writer) (bool, error) {
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		return true, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	evs, err := o.Store.TaskEvents(ctx, id)
	if err != nil {
		return true, fmt.Errorf("read the events of %s for its PR: %w", id, err)
	}
	url, err := waves.HookPRURL(evs)
	if err != nil {
		return true, fmt.Errorf("%s: %w; check the mill database", id, err)
	}
	branch := br.PublishedRef
	if branch == "" {
		branch = br.Name
	}
	comments, err := hook.QueryPRComments(ctx, r, branch, waves.PRNumber(url))
	if errors.Is(err, hook.ErrPRCommentsUnsupported) {
		return false, nil
	}
	if err != nil {
		fmt.Fprintf(stderr, "%s: query the PR comments: %v\n", id, err)
		return true, nil
	}
	in := make([]store.PRCommentInput, 0, len(comments))
	for _, c := range comments {
		var created time.Time
		if c.CreatedAt != "" {
			if created, err = time.Parse(time.RFC3339, c.CreatedAt); err != nil {
				fmt.Fprintf(stderr, "%s: PR comment %s has an unreadable created_at %q; it is stored without one\n", id, c.ID, c.CreatedAt)
			}
		}
		in = append(in, store.PRCommentInput{ID: c.ID, Author: c.Author, CreatedAt: created, URL: c.URL,
			Path: c.Path, Line: c.Line, Body: c.Body, Confirmed: c.Confirmed})
	}
	n, err := o.Store.SyncPRComments(ctx, id, in)
	if err != nil {
		return true, err
	}
	if n == 0 {
		// The sync records pr-comments-seen only for new comments: record the query anyway,
		// so the task is not due again before the status interval.
		goalID, _ := store.SplitTaskID(id)
		if _, err := o.Store.AppendEvent(ctx, "pr-comments-seen", goalID, id,
			store.PRCommentsSeenData{New: 0, Comments: []string{}, Confirmed: []string{}}); err != nil {
			return true, fmt.Errorf("record the PR comments query of %s: %w", id, err)
		}
	}
	return true, nil
}

// sendConfirmed sends taskID back with its confirmed comments, if it has any. A send-back
// that fails is reported on stderr: the comments stay confirmed for the next pass.
func sendConfirmed(ctx context.Context, s *store.Store, id string, out, stderr io.Writer) (Sent, bool, error) {
	list, err := s.ListPRComments(ctx, id)
	if err != nil {
		return Sent{}, false, err
	}
	confirmed := 0
	for _, c := range list {
		if c.State == store.PRCommentConfirmed {
			confirmed++
		}
	}
	if confirmed == 0 {
		return Sent{}, false, nil
	}
	// Origin auto lets the store name the origin: forge when the forge confirmed every
	// comment, otherwise the operator who confirmed the latest one.
	res, err := sendback.Send(ctx, sendback.Options{
		Store: s, TaskID: id, Comments: true, Origin: store.OpOriginAuto, Command: command, Out: stderr,
	})
	if !res.Sent {
		if err == nil {
			err = errors.New("nothing was sent")
		}
		fmt.Fprintf(stderr, "%s: send back %d confirmed PR comment(s): %v; the next pass tries again\n", id, confirmed, err)
		return Sent{}, false, nil
	}
	fmt.Fprintf(out, "%s: sent back with %d confirmed PR comment(s)\n", id, len(res.SentComments))
	if res.ReopenedGoal != "" {
		fmt.Fprintf(out, "%s: goal %s was %s and is reopened (approved)\n", id, res.ReopenedGoal, res.GoalWas)
	}
	return Sent{TaskID: id, Comments: res.SentComments}, true, err
}

// publishedTasks lists the published tasks, of goal when set, by id.
func publishedTasks(ctx context.Context, s *store.Store, goal string) ([]string, error) {
	tasks, err := s.TaskSummaries(ctx, store.TaskPublished)
	if err != nil {
		return nil, fmt.Errorf("list the published tasks: %w", err)
	}
	var ids []string
	for _, t := range tasks {
		if g, _ := store.SplitTaskID(t.ID); goal != "" && g != goal {
			continue
		}
		ids = append(ids, t.ID)
	}
	sort.Strings(ids)
	return ids, nil
}
