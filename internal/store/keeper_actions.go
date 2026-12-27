package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// The kinds of KeeperAction.
const (
	KeeperActionRestacked      = "restacked"
	KeeperActionRepublished    = "republished"
	KeeperActionGateReused     = "gate-reused"
	KeeperActionGateDeferred   = "gate-deferred-to-ci"
	KeeperActionMarkedReady    = "marked-ready"
	KeeperActionLanded         = "landed"
	KeeperActionCIFixStarted   = "ci-fix-started"
	KeeperActionCIFixFinished  = "ci-fix-finished"
	KeeperActionCIRed          = "ci-red"
	KeeperActionCIStaleBase    = "ci-stale-base"
	KeeperActionCIFixFailed    = "ci-fix-failed"
	KeeperActionCIRerun        = "ci-rerun"
	keeperActionEventKindsList = `'task-restacked', 'ci-republished', 'task-published', 'task-gate',
		'gate-deferred-to-ci', 'marked-ready', 'task-landed', 'ci-fix-started', 'ci-fix-nothing',
			'ci-status', 'ci-stale-base', 'ci-rerun'`
)

// KeeperAction is one thing the keeper did to a task, read from the events (and, for finished
// ci-fix work, the keeper work queue). PR is the task's PR URL, "" when none was recorded;
// Detail carries the onto sha, head or commit the action names, "" when none was recorded.
type KeeperAction struct {
	At     time.Time
	Kind   string
	TaskID string
	PR     string
	Detail string
	// Checks holds the names of the failed checks of a ci-red action, and the failed tests of a
	// ci-rerun action; nil for other kinds.
	Checks []string
	// Reason is the CIRerunReason of a ci-rerun action, "" for other kinds or when none was given.
	Reason string
}

// RecentKeeperActions returns the newest limit keeper actions, newest first. goal "" means
// every goal. It reads existing events: task-restacked (restacked, Detail the onto sha),
// ci-republished and every task-published after a task's first (republished, Detail the
// published sha), task-gate with reused (gate-reused), gate-deferred-to-ci, marked-ready,
// task-landed (Detail the commit), ci-fix-started and ci-fix-nothing (ci-fix-started and
// ci-fix-finished), ci-status with state failure (ci-red, Detail the sha, Checks the failed
// check names), ci-stale-base (Detail the target sha), ci-rerun (ci-rerun, Detail the sha, Checks
// the failed tests, Reason the rerun reason), the finished ci-fix keeper work and the
// ci-fix keeper work that ended failed (ci-fix-failed, Detail its outcome). limit <= 0 returns none. It changes
// nothing.
func (s *Store) RecentKeeperActions(ctx context.Context, goal string, limit int) ([]KeeperAction, error) {
	if limit <= 0 {
		return nil, nil
	}
	fail := func(err error) ([]KeeperAction, error) {
		return nil, fmt.Errorf("read recent keeper actions: %w; check that the mill database is readable and retry", err)
	}
	query := `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data FROM events e
		WHERE kind IN (` + keeperActionEventKindsList + `)
		AND (kind != 'ci-status' OR json_extract(data, '$.state') = 'failure')
		AND (kind != 'task-gate' OR json_extract(data, '$.reused') IN (1, 'true'))
		AND (kind != 'task-published' OR EXISTS (SELECT 1 FROM events p WHERE p.kind = 'task-published'
			AND p.task_id = e.task_id AND p.seq < e.seq))`
	var args []any
	if goal != "" {
		query += ` AND (goal_id = ? OR task_id IN (SELECT id FROM tasks WHERE goal_id = ?))`
		args = append(args, goal, goal)
	}
	if s.repo.Root != "" {
		query += ` AND (goal_id IN (SELECT id FROM goals WHERE ` + s.repoCond("repo_root") + `)
			OR ` + s.repoTaskCond("task_id") + `)`
		args = append(args, s.withRepo(s.withRepo()...)...)
	}
	query += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit)
	events, err := s.queryEvents(ctx, query, args...)
	if err != nil {
		return fail(err)
	}
	var out []KeeperAction
	for _, e := range events {
		a, err := keeperActionOf(e)
		if err != nil {
			return fail(err)
		}
		out = append(out, a)
	}

	work, err := s.finishedCIFixWork(ctx, goal, limit, KeeperWorkDone)
	if err != nil {
		return fail(err)
	}
	out = append(out, work...)
	failed, err := s.finishedCIFixWork(ctx, goal, limit, KeeperWorkFailed)
	if err != nil {
		return fail(err)
	}
	out = append(out, failed...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	if len(out) > limit {
		out = out[:limit]
	}

	prs := map[string]string{}
	for i := range out {
		id := out[i].TaskID
		if id == "" {
			continue
		}
		pr, ok := prs[id]
		if !ok {
			b, err := s.GetBranch(ctx, id)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return fail(err)
			}
			pr = b.PRURL
			prs[id] = pr
		}
		out[i].PR = pr
	}
	return out, nil
}

// keeperActionOf maps the event e, already selected as a keeper action, to its action.
func keeperActionOf(e Event) (KeeperAction, error) {
	a := KeeperAction{At: e.At, TaskID: e.TaskID}
	decode := func(v any) error {
		if err := json.Unmarshal(e.Data, v); err != nil {
			return fmt.Errorf("corrupt %s event %d: %w", e.Kind, e.Seq, err)
		}
		return nil
	}
	switch e.Kind {
	case "task-restacked":
		var d TaskRestackedData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionRestacked, d.OntoSHA
	case "ci-republished":
		var d CIRepublishedData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionRepublished, d.SHA
	case "task-published":
		var d TaskPublishedData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionRepublished, d.SHA
	case "task-gate":
		var d TaskGateData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionGateReused, d.Head
	case "gate-deferred-to-ci":
		var d GateDeferredToCIData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionGateDeferred, d.OntoSHA
	case "marked-ready":
		var d MarkedReadyData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionMarkedReady, d.Head
	case "task-landed":
		var d TaskLandedData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionLanded, d.Commit
	case "ci-fix-started", "ci-fix-nothing":
		var d CIFixData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionCIFixStarted, d.SHA
		if e.Kind == "ci-fix-nothing" {
			a.Kind = KeeperActionCIFixFinished
		}
	case "ci-status":
		var d CIStatusData
		if err := decode(&d); err != nil {
			return a, err
		}
		var checks []struct {
			Name  string `json:"name"`
			State string `json:"state"`
		}
		if len(d.Checks) > 0 {
			if err := json.Unmarshal(d.Checks, &checks); err != nil {
				return a, fmt.Errorf("corrupt %s event %d: checks: %w", e.Kind, e.Seq, err)
			}
		}
		a.Kind, a.Detail = KeeperActionCIRed, d.SHA
		for _, c := range checks {
			if c.State == "failure" {
				a.Checks = append(a.Checks, c.Name)
			}
		}
	case "ci-stale-base":
		var d CIStaleBaseData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail = KeeperActionCIStaleBase, d.Target
	case "ci-rerun":
		var d CIRerunData
		if err := decode(&d); err != nil {
			return a, err
		}
		a.Kind, a.Detail, a.Checks, a.Reason = KeeperActionCIRerun, d.SHA, d.Failed, d.Reason
	default:
		return a, fmt.Errorf("event %d: kind %s is not a keeper action", e.Seq, e.Kind)
	}
	return a, nil
}

// finishedCIFixWork lists the newest limit ci-fix keeper work items that ended in state (done
// or failed), as ci-fix-finished actions, or ci-fix-failed actions with their outcome as Detail.
func (s *Store) finishedCIFixWork(ctx context.Context, goal string, limit int, state string) ([]KeeperAction, error) {
	query := `SELECT id, task_id, ended_at, COALESCE(outcome, '') FROM keeper_work
		WHERE kind = ? AND state = ? AND ended_at IS NOT NULL AND ended_at != ''`
	args := []any{KeeperWorkCIFix, state}
	if goal != "" {
		query += ` AND task_id IN (SELECT id FROM tasks WHERE goal_id = ?)`
		args = append(args, goal)
	}
	query += ` AND ` + s.repoTaskCond("task_id") + ` ORDER BY ended_at DESC, id DESC LIMIT ?`
	args = append(args, s.withRepo()...)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KeeperAction
	for rows.Next() {
		var id int64
		var task, ended, outcome string
		if err := rows.Scan(&id, &task, &ended, &outcome); err != nil {
			return nil, err
		}
		at, err := rowTime("keeper_work", id, "ended_at", ended)
		if err != nil {
			return nil, err
		}
		a := KeeperAction{At: at, Kind: KeeperActionCIFixFinished, TaskID: task}
		if state == KeeperWorkFailed {
			a.Kind, a.Detail = KeeperActionCIFixFailed, outcome
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}
