package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// on_event delivery keeps, per repository, a cursor (the last delivered event seq) and at
// most one in-flight claim on the events after it. A process claims (cursor, newest] with
// ClaimEventHookRange, delivers those events, and moves the cursor with
// AdvanceEventHookCursor, which also drops the claim. While it holds the claim it may record
// the Needs-you keys it reported with SetReportedNeeds. A claim whose holder died is taken
// over, so an event is delivered at least once, and two live processes never deliver the
// same range.

// EventHookClaim is the result of ClaimEventHookRange.
type EventHookClaim struct {
	// Initialized is set when the repository had no cursor: the cursor was set to the newest
	// event seq of the repository and nothing was claimed, so older events are not replayed.
	Initialized bool
	// From is the cursor the claim starts after; To is the newest seq it covers. Pass To to
	// AdvanceEventHookCursor once Events are delivered.
	From, To int64
	// Events are the task-status and run-died events of the repository with From < seq <= To,
	// in seq order.
	Events []Event
}

// eventHookRow is the on_event state of a repository as stored in repo_state.
type eventHookRow struct {
	cursor  sql.NullInt64
	claimTo int64
	holder  TaskClaim // Owner '' = no claim
	at      sql.NullString
}

func scanEventHookRow(ctx context.Context, q rowQueryer, root string) (eventHookRow, bool, error) {
	var r eventHookRow
	err := q.QueryRowContext(ctx, `SELECT event_seq, event_claim_to, event_claim_owner, event_claim_pid,
		event_claim_command, event_claim_executable, event_claim_at FROM repo_state WHERE repo_root = ?`, root).
		Scan(&r.cursor, &r.claimTo, &r.holder.Owner, &r.holder.PID, &r.holder.Command, &r.holder.Executable, &r.at)
	if errors.Is(err, sql.ErrNoRows) {
		return eventHookRow{}, false, nil
	}
	if err != nil {
		return eventHookRow{}, false, err
	}
	r.holder.TaskID = "on_event of " + root
	return r, true, nil
}

// eventHookRepoCond keeps the events whose goal or task belongs to the repository passed
// twice as its placeholders; rows without a repository belong to every repository.
const eventHookRepoCond = `(goal_id IN (SELECT id FROM goals WHERE repo_root IN ('', ?))
	OR task_id IN (SELECT id FROM tasks WHERE repo_root IN ('', ?)))`

// ClaimEventHookRange claims the undelivered on_event events of the repository at root for
// holder. When the repository has no cursor yet it sets the cursor to the newest event seq of
// the repository and claims nothing (Initialized). ok is false when another live process
// holds the claim. A claim held by a dead process, or by holder itself, is taken over and
// extended to the newest event. Otherwise it claims (cursor, newest] and returns the
// task-status and run-died events of the repository in that range, in seq order.
//
// Like ClaimTasks it judges the holder's liveness (ps) before the write transaction, and
// treats a claim that changed since that read as held by a live process.
func (s *Store) ClaimEventHookRange(ctx context.Context, root string, holder Claimer) (c EventHookClaim, ok bool, err error) {
	if root == "" {
		return EventHookClaim{}, false, errors.New("claim on_event events: the repository root is empty; pass the root of the git repository")
	}
	if holder.Owner == "" {
		return EventHookClaim{}, false, errors.New("claim on_event events: the claimer has no owner; build it with NewClaimer")
	}
	read, _, err := scanEventHookRow(ctx, s.db, root)
	if err != nil {
		return EventHookClaim{}, false, fmt.Errorf("read the on_event claim of %s: %w; check that the mill database is readable and retry", root, err)
	}
	var dead eventHookRow // the claim judged dead before the transaction; Owner '' = none
	if read.holder.Owner != "" && read.holder.Owner != holder.Owner {
		alive, err := s.claimsAlive([]TaskClaim{read.holder})
		if err != nil {
			return EventHookClaim{}, false, fmt.Errorf("check the holder of the on_event claim of %s: %w", root, err)
		}
		if alive[0] {
			return EventHookClaim{}, false, nil
		}
		dead = read
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EventHookClaim{}, false, fmt.Errorf("claim on_event events of %s: %w; check that the mill database is writable and retry", root, err)
	}
	defer tx.Rollback()
	cur, _, err := scanEventHookRow(ctx, tx, root)
	if err != nil {
		return EventHookClaim{}, false, fmt.Errorf("read the on_event claim of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if o := cur.holder.Owner; o != "" && o != holder.Owner &&
		(o != dead.holder.Owner || cur.at != dead.at || cur.claimTo != dead.claimTo) {
		// Claimed, or claimed again, since the read: its process has just claimed, so it is
		// alive.
		return EventHookClaim{}, false, nil
	}
	var newest int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE `+eventHookRepoCond,
		root, root).Scan(&newest); err != nil {
		return EventHookClaim{}, false, fmt.Errorf("read the newest event of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if !cur.cursor.Valid {
		if _, err := tx.ExecContext(ctx, `INSERT INTO repo_state (repo_root, event_seq) VALUES (?, ?)
			ON CONFLICT(repo_root) DO UPDATE SET event_seq = excluded.event_seq, event_claim_to = 0,
			event_claim_owner = '', event_claim_pid = 0, event_claim_command = '', event_claim_executable = '',
			event_claim_at = NULL`, root, newest); err != nil {
			return EventHookClaim{}, false, fmt.Errorf("start the on_event cursor of %s: %w; check that the mill database is writable and retry", root, err)
		}
		if err := tx.Commit(); err != nil {
			return EventHookClaim{}, false, fmt.Errorf("start the on_event cursor of %s: %w; check that the mill database is writable and retry", root, err)
		}
		return EventHookClaim{Initialized: true, From: newest, To: newest}, true, nil
	}
	from := cur.cursor.Int64
	// Dropped goals take their events with them, so the newest seq may fall below the cursor.
	to := max(newest, from)
	if _, err := tx.ExecContext(ctx, `UPDATE repo_state SET event_claim_to = ?, event_claim_owner = ?,
		event_claim_pid = ?, event_claim_command = ?, event_claim_executable = ?, event_claim_at = ?
		WHERE repo_root = ?`,
		to, holder.Owner, holder.PID, holder.Command, holder.Executable, s.ts(), root); err != nil {
		return EventHookClaim{}, false, fmt.Errorf("claim on_event events of %s: %w; check that the mill database is writable and retry", root, err)
	}
	if err := tx.Commit(); err != nil {
		return EventHookClaim{}, false, fmt.Errorf("claim on_event events of %s: %w; check that the mill database is writable and retry", root, err)
	}
	// The store has one connection, so the events are read after the commit. The claim keeps
	// the range to this holder and events are append-only, so the read sees the same range.
	// If it fails the claim stays with holder, and its next claim takes the range again.
	events, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE seq > ? AND seq <= ? AND kind IN ('task-status', 'run-died') AND `+eventHookRepoCond+` ORDER BY seq`,
		from, to, root, root)
	if err != nil {
		return EventHookClaim{}, false, fmt.Errorf("read the on_event events of %s after seq %d: %w; check that the mill database is readable and claim again", root, from, err)
	}
	return EventHookClaim{From: from, To: to, Events: events}, true, nil
}

// AdvanceEventHookCursor sets the on_event cursor of the repository at root to to and drops
// holder's claim. It changes nothing and returns an error when holder no longer holds the
// claim, or when to lies outside the claimed range.
func (s *Store) AdvanceEventHookCursor(ctx context.Context, root string, holder Claimer, to int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("advance the on_event cursor of %s: %w; check that the mill database is writable and retry", root, err)
	}
	defer tx.Rollback()
	cur, _, err := scanEventHookRow(ctx, tx, root)
	if err != nil {
		return fmt.Errorf("read the on_event claim of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if err := eventHookClaimLost(root, cur, holder); err != nil {
		return fmt.Errorf("advance the on_event cursor to %d: %w", to, err)
	}
	if to < cur.cursor.Int64 || to > cur.claimTo {
		return fmt.Errorf("advance the on_event cursor of %s to %d: outside the claimed range (%d, %d]; pass the To of the claim",
			root, to, cur.cursor.Int64, cur.claimTo)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repo_state SET event_seq = ?, event_claim_to = 0, event_claim_owner = '',
		event_claim_pid = 0, event_claim_command = '', event_claim_executable = '', event_claim_at = NULL
		WHERE repo_root = ? AND event_claim_owner = ?`, to, root, holder.Owner); err != nil {
		return fmt.Errorf("advance the on_event cursor of %s to %d: %w; check that the mill database is writable and retry", root, to, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("advance the on_event cursor of %s to %d: %w; check that the mill database is writable and retry", root, to, err)
	}
	return nil
}

// eventHookClaimLost returns an error when holder does not hold the on_event claim in r.
func eventHookClaimLost(root string, r eventHookRow, holder Claimer) error {
	switch {
	case r.holder.Owner == holder.Owner && holder.Owner != "" && r.cursor.Valid:
		return nil
	case r.holder.Owner == "":
		return fmt.Errorf("the on_event claim of %s was lost: nobody holds it; claim the events again", root)
	default:
		return fmt.Errorf("the on_event claim of %s was lost: mill %s (pid %d) took it over; claim the events again",
			root, r.holder.Command, r.holder.PID)
	}
}

// ReportedNeeds returns the Needs-you keys recorded as reported for the repository at root;
// initialized is false when none were ever recorded.
func (s *Store) ReportedNeeds(ctx context.Context, root string) (keys []string, initialized bool, err error) {
	var v sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT reported_needs FROM repo_state WHERE repo_root = ?`, root).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !v.Valid) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read the reported Needs-you items of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if err := json.Unmarshal([]byte(v.String), &keys); err != nil {
		return nil, false, fmt.Errorf("the reported Needs-you items of %s are corrupt: %w; unset and set on_event again to reset them", root, err)
	}
	return keys, true, nil
}

// SetReportedNeeds records keys as the Needs-you keys reported for the repository at root.
// Only the holder of the on_event claim may set them, so two processes cannot both report
// one item; it returns an error and changes nothing when holder does not hold the claim.
func (s *Store) SetReportedNeeds(ctx context.Context, root string, holder Claimer, keys []string) error {
	if keys == nil {
		keys = []string{}
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return fmt.Errorf("encode the reported Needs-you items of %s: %w; retry", root, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record the reported Needs-you items of %s: %w; check that the mill database is writable and retry", root, err)
	}
	defer tx.Rollback()
	cur, _, err := scanEventHookRow(ctx, tx, root)
	if err != nil {
		return fmt.Errorf("read the on_event claim of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if err := eventHookClaimLost(root, cur, holder); err != nil {
		return fmt.Errorf("record the reported Needs-you items: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE repo_state SET reported_needs = ? WHERE repo_root = ? AND event_claim_owner = ?`,
		string(b), root, holder.Owner); err != nil {
		return fmt.Errorf("record the reported Needs-you items of %s: %w; check that the mill database is writable and retry", root, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record the reported Needs-you items of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}

// ResetEventHook clears the on_event cursor, claim and reported Needs-you keys of the
// repository at root. It writes nothing when they are already clear.
func (s *Store) ResetEventHook(ctx context.Context, root string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE repo_state SET event_seq = NULL, event_claim_to = 0,
		event_claim_owner = '', event_claim_pid = 0, event_claim_command = '', event_claim_executable = '',
		event_claim_at = NULL, reported_needs = NULL
		WHERE repo_root = ? AND (event_seq IS NOT NULL OR event_claim_owner != '' OR reported_needs IS NOT NULL)`,
		root); err != nil {
		return fmt.Errorf("reset the on_event state of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}
