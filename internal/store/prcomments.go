package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// States of a pull request comment.
const (
	PRCommentNew       = "new"       // seen on the forge, not yet confirmed or ignored
	PRCommentConfirmed = "confirmed" // to send back to the agent with the next send-back
	PRCommentIgnored   = "ignored"   // the operator decided not to act on it
	PRCommentSent      = "sent"      // sent back to the agent
)

// PRCommentInput is one review comment of a task's pull request as the forge reports it.
type PRCommentInput struct {
	ID        string
	Author    string
	CreatedAt time.Time
	URL       string
	Path      string // "" for a comment on the whole pull request
	Line      int
	Body      string
	// Confirmed reports that the forge marks the comment as confirmed (to act on).
	Confirmed bool
}

// PRComment is a stored pull request comment of a task.
type PRComment struct {
	TaskID        string    `json:"task_id"`
	ID            string    `json:"comment_id"`
	Author        string    `json:"author"`
	CreatedAt     time.Time `json:"created_at"`
	URL           string    `json:"url"`
	Path          string    `json:"path"`
	Line          int       `json:"line"`
	Body          string    `json:"body"`
	State         string    `json:"state"`
	ConfirmOrigin string    `json:"confirm_origin"`
	FirstSeen     time.Time `json:"first_seen"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// prCommentTaskTx returns the goal id of task and refuses a missing task or a task of
// another repository.
func (s *Store) prCommentTaskTx(ctx context.Context, tx *sql.Tx, task string) (string, error) {
	var g string
	var repo Repo
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`, task).
		Scan(&g, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("task %s: %w", task, ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("task %s: %w", task, err)
	}
	if err := s.otherRepo("task", task, repo); err != nil {
		return "", err
	}
	return g, nil
}

// SyncPRComments stores the pull request comments of task the forge reports and returns how
// many it had not seen before. An unseen comment is stored as new, or as confirmed with origin
// forge when the forge marks it confirmed. A comment still new takes the reported body, path
// and line, and becomes confirmed (origin forge) when the forge confirms it. Confirmed,
// ignored and sent comments are left as they are.
func (s *Store) SyncPRComments(ctx context.Context, task string, comments []PRCommentInput) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("sync the pull request comments of %s: %w", task, err)
	}
	defer tx.Rollback()
	g, err := s.prCommentTaskTx(ctx, tx, task)
	if err != nil {
		return 0, fmt.Errorf("sync the pull request comments of %s: %w", task, err)
	}
	now := s.ts()
	var seen, seenConfirmed []string
	for _, c := range comments {
		if c.ID == "" {
			return 0, fmt.Errorf("sync the pull request comments of %s: a comment has no id; the forge reply is incomplete, nothing was stored", task)
		}
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM pr_comments WHERE task_id = ? AND comment_id = ?`, task, c.ID).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			state, origin := PRCommentNew, ""
			if c.Confirmed {
				state, origin = PRCommentConfirmed, OpOriginForge
				seenConfirmed = append(seenConfirmed, c.ID)
			}
			created := ""
			if !c.CreatedAt.IsZero() {
				created = c.CreatedAt.UTC().Format(timeLayout)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO pr_comments
				(task_id, comment_id, author, created_at, url, path, line, body, state, confirm_origin, first_seen, updated_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				task, c.ID, c.Author, created, c.URL, c.Path, c.Line, c.Body, state, origin, now, now); err != nil {
				return 0, fmt.Errorf("sync the pull request comments of %s: store comment %s: %w", task, c.ID, err)
			}
			seen = append(seen, c.ID)
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("sync the pull request comments of %s: read comment %s: %w", task, c.ID, err)
		}
		if state != PRCommentNew {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE pr_comments SET body = ?, path = ?, line = ?, updated_at = ?
			WHERE task_id = ? AND comment_id = ? AND (body <> ? OR path <> ? OR line <> ?)`,
			c.Body, c.Path, c.Line, now, task, c.ID, c.Body, c.Path, c.Line); err != nil {
			return 0, fmt.Errorf("sync the pull request comments of %s: update comment %s: %w", task, c.ID, err)
		}
		if c.Confirmed {
			if err := s.setPRCommentStateTx(ctx, tx, task, c.ID, PRCommentConfirmed, OpOriginForge); err != nil {
				return 0, fmt.Errorf("sync the pull request comments of %s: %w", task, err)
			}
			if err := s.appendEventTx(ctx, tx, "pr-comment-confirmed", g, task,
				PRCommentStateData{CommentID: c.ID, Origin: OpOriginForge}); err != nil {
				return 0, err
			}
		}
	}
	if len(seen) > 0 {
		if seenConfirmed == nil {
			seenConfirmed = []string{}
		}
		if err := s.appendEventTx(ctx, tx, "pr-comments-seen", g, task,
			PRCommentsSeenData{New: len(seen), Comments: seen, Confirmed: seenConfirmed}); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("sync the pull request comments of %s: %w", task, err)
	}
	return len(seen), nil
}

func (s *Store) setPRCommentStateTx(ctx context.Context, tx *sql.Tx, task, id, state, origin string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE pr_comments SET state = ?, confirm_origin = ?, updated_at = ?
		WHERE task_id = ? AND comment_id = ?`, state, origin, s.ts(), task, id); err != nil {
		return fmt.Errorf("set comment %s %s: %w", id, state, err)
	}
	return nil
}

// ListPRComments returns the stored pull request comments of task, oldest first.
func (s *Store) ListPRComments(ctx context.Context, task string) ([]PRComment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT task_id, comment_id, author, created_at, url, path, line, body,
		state, confirm_origin, first_seen, updated_at
		FROM pr_comments WHERE task_id = ? ORDER BY first_seen, created_at, comment_id`, task)
	if err != nil {
		return nil, fmt.Errorf("list the pull request comments of %s: %w", task, err)
	}
	defer rows.Close()
	var out []PRComment
	for rows.Next() {
		var c PRComment
		var created, first, updated string
		if err := rows.Scan(&c.TaskID, &c.ID, &c.Author, &created, &c.URL, &c.Path, &c.Line, &c.Body,
			&c.State, &c.ConfirmOrigin, &first, &updated); err != nil {
			return nil, fmt.Errorf("list the pull request comments of %s: %w", task, err)
		}
		for _, f := range []struct {
			s string
			t *time.Time
		}{{created, &c.CreatedAt}, {first, &c.FirstSeen}, {updated, &c.UpdatedAt}} {
			if f.s == "" {
				continue
			}
			t, err := parseTime(f.s)
			if err != nil {
				return nil, fmt.Errorf("list the pull request comments of %s: comment %s has an unreadable time %q: %w", task, c.ID, f.s, err)
			}
			*f.t = t
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list the pull request comments of %s: %w", task, err)
	}
	return out, nil
}

// ConfirmPRComments marks the comments ids of task confirmed by origin (cli, dashboard or
// forge), so the next send-back sends them. Only new and ignored comments can be confirmed;
// an unknown id or a comment in another state is an error and nothing is changed.
func (s *Store) ConfirmPRComments(ctx context.Context, task string, ids []string, origin string) error {
	switch origin {
	case OpOriginCLI, OpOriginDashboard, OpOriginForge:
	default:
		return fmt.Errorf("confirm the pull request comments of %s: unknown origin %q; use %s, %s or %s",
			task, origin, OpOriginCLI, OpOriginDashboard, OpOriginForge)
	}
	return s.changePRComments(ctx, "confirm", task, ids, PRCommentConfirmed, origin,
		[]string{PRCommentNew, PRCommentIgnored})
}

// IgnorePRComments marks the comments ids of task ignored: no send-back sends them and the
// forge cannot confirm them again. Only new and confirmed comments can be ignored; an unknown
// id or a comment in another state is an error and nothing is changed.
func (s *Store) IgnorePRComments(ctx context.Context, task string, ids []string) error {
	return s.changePRComments(ctx, "ignore", task, ids, PRCommentIgnored, "",
		[]string{PRCommentNew, PRCommentConfirmed})
}

func (s *Store) changePRComments(ctx context.Context, verb, task string, ids []string, to, origin string, from []string) error {
	if len(ids) == 0 {
		return fmt.Errorf("%s the pull request comments of %s: no comment ids given; name the comments to %s", verb, task, verb)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s the pull request comments of %s: %w", verb, task, err)
	}
	defer tx.Rollback()
	g, err := s.prCommentTaskTx(ctx, tx, task)
	if err != nil {
		return fmt.Errorf("%s the pull request comments of %s: %w", verb, task, err)
	}
	for _, id := range ids {
		var state string
		err := tx.QueryRowContext(ctx, `SELECT state FROM pr_comments WHERE task_id = ? AND comment_id = ?`, task, id).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%s the pull request comments of %s: comment %s is unknown; list the task's comments for their ids; nothing was changed", verb, task, id)
		}
		if err != nil {
			return fmt.Errorf("%s the pull request comments of %s: read comment %s: %w", verb, task, id, err)
		}
		ok := false
		for _, f := range from {
			ok = ok || state == f
		}
		if !ok {
			return fmt.Errorf("%s the pull request comments of %s: comment %s is %s; only %s comments can be %s; nothing was changed",
				verb, task, id, state, strings.Join(from, " or "), to)
		}
		if err := s.setPRCommentStateTx(ctx, tx, task, id, to, origin); err != nil {
			return fmt.Errorf("%s the pull request comments of %s: %w", verb, task, err)
		}
		data := PRCommentStateData{CommentID: id, Origin: origin}
		if to == PRCommentConfirmed {
			err = s.appendEventTx(ctx, tx, "pr-comment-confirmed", g, task, data)
		} else {
			err = s.appendEventTx(ctx, tx, "pr-comment-ignored", g, task, data)
		}
		if err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s the pull request comments of %s: %w", verb, task, err)
	}
	return nil
}

// SendBackPRComments sends the confirmed pull request comments of task back to the agent, in
// one transaction: it does what RequestChanges does (the task goes pending with findings
// recorded for attempt), marks every confirmed comment sent, and appends one send_back
// operator-action event. The event's origin is extraOrigin when it is set (the operator who
// sent the comments: cli or dashboard); otherwise it is the origin of the most recently
// confirmed comment that an operator confirmed, or forge when the forge confirmed them all.
// It returns the ids of the sent comments and refuses, changing nothing, when no comment is
// confirmed.
func (s *Store) SendBackPRComments(ctx context.Context, task string, attempt int, findings any, reason, extraOrigin string) ([]string, error) {
	switch extraOrigin {
	case "", OpOriginCLI, OpOriginDashboard, OpOriginForge:
	default:
		return nil, fmt.Errorf("send back the pull request comments of %s: unknown origin %q; use %s, %s or %s",
			task, extraOrigin, OpOriginCLI, OpOriginDashboard, OpOriginForge)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
	}
	defer tx.Rollback()
	g, err := s.prCommentTaskTx(ctx, tx, task)
	if err != nil {
		return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
	}
	if g == "" {
		return nil, fmt.Errorf("send back the pull request comments of %s: the task belongs to no goal, so the send-back cannot be recorded; only goal tasks have pull request comments", task)
	}
	rows, err := tx.QueryContext(ctx, `SELECT comment_id, confirm_origin, updated_at FROM pr_comments
		WHERE task_id = ? AND state = ? ORDER BY first_seen, created_at, comment_id`, task, PRCommentConfirmed)
	if err != nil {
		return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
	}
	var ids []string
	origin := OpOriginForge
	var latest string
	for rows.Next() {
		var id, o, at string
		if err := rows.Scan(&id, &o, &at); err != nil {
			rows.Close()
			return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
		}
		ids = append(ids, id)
		if o != OpOriginForge && o != "" && at >= latest {
			origin, latest = o, at
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
	}
	rows.Close()
	if len(ids) == 0 {
		return nil, fmt.Errorf("send back the pull request comments of %s: no comment is confirmed; confirm the comments to send first", task)
	}
	if extraOrigin != "" {
		origin = extraOrigin
	}

	if err := s.appendEventTx(ctx, tx, "attempt-findings", g, task,
		map[string]any{"attempt": attempt, "findings": findings}); err != nil {
		return nil, err
	}
	if _, _, err := s.setTaskStatusTx(ctx, tx, task, TaskPending, "", reason, statusOpts{sentBack: true}); err != nil {
		return nil, err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, task,
		TaskStatusData{Status: TaskPending, Reason: reason, SentBack: true}); err != nil {
		return nil, err
	}
	if err := s.clearApprovalTx(ctx, tx, g, task, "changes requested: "+reason); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE pr_comments SET state = ?, updated_at = ? WHERE task_id = ? AND state = ?`,
		PRCommentSent, s.ts(), task, PRCommentConfirmed); err != nil {
		return nil, fmt.Errorf("send back the pull request comments of %s: mark the comments sent: %w", task, err)
	}
	if err := s.appendEventTx(ctx, tx, "pr-comments-sent", g, task,
		PRCommentsSentData{Attempt: attempt, Comments: ids, Origin: origin}); err != nil {
		return nil, err
	}
	if err := s.appendEventTx(ctx, tx, "operator-action", g, task, OperatorActionData{
		Action: OpSendBack, Origin: origin, Task: task, Detail: "pull request comments " + strings.Join(ids, ", "),
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("send back the pull request comments of %s: %w", task, err)
	}
	return ids, nil
}

// PRCommentsUnsupportedRecorded reports whether a pr-comments-unsupported event for command
// was recorded on a goal of the repository whose root is repo, so the caller warns about it
// only once. When the events cannot be read it reports false: the caller warns (and records)
// again rather than staying silent.
func (s *Store) PRCommentsUnsupportedRecorded(ctx context.Context, repo, command string) bool {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events e JOIN goals g ON g.id = e.goal_id
		WHERE e.kind = 'pr-comments-unsupported' AND g.repo_root = ? AND json_extract(e.data, '$.command') = ?`,
		repo, command).Scan(&n); err != nil {
		return false
	}
	return n > 0
}
