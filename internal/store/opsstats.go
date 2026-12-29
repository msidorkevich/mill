package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// opReasonRetry is scheduler.ReasonRetry, the reason of the task-status pending event a retry
// writes; declared here because the store cannot import the scheduler.
const opReasonRetry = "retry requested"

// OpOriginNotRecorded is the origin of an intervention rebuilt from legacy events, whose
// origin was not recorded.
const OpOriginNotRecorded = "not recorded"

// opEventKinds maps the existing events that record an operator command to their action. Each
// is written only by that command, so it is the one source of its kind's count:
//   - task-spec-updated: `mill task edit` (UpdateGoalTaskSpec). UpdateTaskSpec, used by
//     `mill task run --retry` and by `mill task edit` of a task without a goal, writes it
//     without a goal id, so those events belong to no goal and are not counted.
//   - goal-plan-updated: `mill plan edit` (UpdateGoalPlan); no other writer.
//   - task-added: `mill goal add-task` (AddGoalTask); no other writer.
//   - task-dropped: `mill task drop` (DropTask); the only other caller is the storetest
//     helper, which runs in tests only.
//
// Operator-action events with one of these actions are ignored, so no edit, plan edit, added
// task or drop is counted twice.
var opEventKinds = map[string]string{
	"task-spec-updated": OpEdit,
	"goal-plan-updated": OpPlanEdit,
	"task-added":        OpAddTask,
	"task-dropped":      OpDrop,
}

// GoalOps is the number of operator interventions on one goal, by action (OpKinds).
type GoalOps struct {
	Goal     string `json:"goal"`
	Recorded bool   `json:"recorded"`
	// Counts has one entry per OpKinds action; a nil count (JSON null) was not recorded.
	Counts map[string]*int `json:"counts"`
	// Total sums the known counts.
	Total int `json:"total"`
}

// OpEntry is one operator intervention on a goal.
type OpEntry struct {
	At     time.Time `json:"at"`
	Action string    `json:"action"`
	Origin string    `json:"origin"`
	Task   string    `json:"task,omitempty"`
	Detail string    `json:"detail,omitempty"`
}

// legacyOpKinds are the actions a goal created before ops_recorded has a source for.
var legacyOpKinds = map[string]bool{OpRetry: true, OpEdit: true, OpPlanEdit: true, OpAddTask: true, OpDrop: true}

// GoalOps returns one row per goal of the repository, ordered by goal id (newest last), and a
// total row (goal "total"). For a goal whose operator actions are recorded, edits, plan edits,
// added and dropped tasks come from their own events (opEventKinds) and every other action
// from operator-action events. For a goal created before that (ops_recorded = 0), retries are
// the groups of task-status retry events (see GoalOpsList), and the actions without a legacy
// source are nil. In the total row an action is nil only when it is nil for every goal. It
// changes nothing.
func (s *Store) GoalOps(ctx context.Context) (rows []GoalOps, total GoalOps, err error) {
	r, err := s.db.QueryContext(ctx, `SELECT id, ops_recorded FROM goals WHERE `+s.repoCond("repo_root"), s.repoArgs()...)
	if err != nil {
		return nil, GoalOps{}, fmt.Errorf("read goal interventions: read goals: %w", err)
	}
	defer r.Close()
	recorded := map[string]bool{}
	var ids []string
	for r.Next() {
		var id string
		var rec int
		if err := r.Scan(&id, &rec); err != nil {
			return nil, GoalOps{}, fmt.Errorf("read goal interventions: read goals: %w", err)
		}
		ids = append(ids, id)
		recorded[id] = rec != 0
	}
	if err := r.Err(); err != nil {
		return nil, GoalOps{}, fmt.Errorf("read goal interventions: read goals: %w", err)
	}
	r.Close()
	sort.Slice(ids, func(i, j int) bool { return goalIDLess(ids[i], ids[j]) })

	entries, err := s.opEntries(ctx, "", recorded)
	if err != nil {
		return nil, GoalOps{}, err
	}
	total = GoalOps{Goal: "total", Counts: map[string]*int{}}
	for _, k := range OpKinds {
		total.Counts[k] = nil
	}
	rows = make([]GoalOps, 0, len(ids))
	for _, id := range ids {
		row := GoalOps{Goal: id, Recorded: recorded[id], Counts: map[string]*int{}}
		for _, k := range OpKinds {
			if row.Recorded || legacyOpKinds[k] {
				row.Counts[k] = new(int)
			} else {
				row.Counts[k] = nil
			}
		}
		for _, e := range entries[id] {
			if n := row.Counts[e.Action]; n != nil {
				*n++
				row.Total++
			}
		}
		for _, k := range OpKinds {
			if n := row.Counts[k]; n != nil {
				if total.Counts[k] == nil {
					total.Counts[k] = new(int)
				}
				*total.Counts[k] += *n
				total.Total += *n
			}
		}
		rows = append(rows, row)
	}
	return rows, total, nil
}

// GoalOpsList returns the interventions on goalID oldest first, and whether its operator
// actions are recorded. Edits, plan edits, added and dropped tasks have origin cli; the
// retries of a goal whose actions are not recorded have origin "not recorded", one entry per
// group of task-status retry events sharing a second. It returns ErrNotFound for an unknown
// goal, *OtherRepoError for a goal of another repository than the store's, and changes nothing.
func (s *Store) GoalOpsList(ctx context.Context, goalID string) ([]OpEntry, bool, error) {
	var rec int
	var repo Repo
	err := s.db.QueryRowContext(ctx, `SELECT ops_recorded, repo_root, repo_remote FROM goals WHERE id = ?`, goalID).
		Scan(&rec, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err != nil {
		return nil, false, fmt.Errorf("read interventions of goal %s: %w", goalID, err)
	}
	if err := s.otherRepo("goal", goalID, repo); err != nil {
		return nil, false, err
	}
	entries, err := s.opEntries(ctx, goalID, map[string]bool{goalID: rec != 0})
	if err != nil {
		return nil, false, err
	}
	return entries[goalID], rec != 0, nil
}

// opEntries returns the interventions of the goals in recorded (goal id -> ops recorded),
// oldest first, or of goalID only when it is not empty.
func (s *Store) opEntries(ctx context.Context, goalID string, recorded map[string]bool) (map[string][]OpEntry, error) {
	q := `SELECT seq, at, kind, goal_id, COALESCE(task_id, ''), data FROM events
		WHERE goal_id IS NOT NULL AND kind IN ('task-spec-updated', 'goal-plan-updated', 'task-added',
			'task-dropped', 'operator-action', 'task-status')`
	var args []any
	if goalID != "" {
		q += ` AND goal_id = ?`
		args = append(args, goalID)
	}
	r, err := s.db.QueryContext(ctx, q+` ORDER BY seq`, args...)
	if err != nil {
		return nil, fmt.Errorf("read goal interventions: %w", err)
	}
	defer r.Close()
	out := map[string][]OpEntry{}
	// legacy retry group of each goal being built: its second and its tasks.
	type group struct {
		sec   int64
		idx   int
		tasks []string
	}
	groups := map[string]*group{}
	for r.Next() {
		var seq int64
		var at, kind, goal, task, data string
		if err := r.Scan(&seq, &at, &kind, &goal, &task, &data); err != nil {
			return nil, fmt.Errorf("read goal interventions: %w", err)
		}
		rec, ok := recorded[goal]
		if !ok {
			continue // a goal of another repository, or a deleted goal
		}
		t, err := parseTime(at)
		if err != nil {
			return nil, fmt.Errorf("read goal interventions: event %d: bad timestamp %q: %w; check the mill database", seq, at, err)
		}
		corrupt := func(err error) error {
			return fmt.Errorf("read goal interventions: corrupt %s event %d: %w; check the mill database", kind, seq, err)
		}
		switch kind {
		case "operator-action":
			if !rec {
				continue // legacy goals have no recorded actions to count
			}
			var d OperatorActionData
			if err := json.Unmarshal([]byte(data), &d); err != nil {
				return nil, corrupt(err)
			}
			if _, own := opActionsWithEvent[d.Action]; own {
				continue // counted from its own event kind
			}
			if d.Origin == OpOriginAuto {
				continue // mill acting on its own, not an operator intervention
			}
			if task == "" {
				task = d.Task
			}
			out[goal] = append(out[goal], OpEntry{At: t, Action: d.Action, Origin: d.Origin, Task: task, Detail: d.Detail})
		case "task-status":
			if rec {
				continue // recorded goals count retries from operator-action events
			}
			var d TaskStatusData
			if err := json.Unmarshal([]byte(data), &d); err != nil {
				return nil, corrupt(err)
			}
			if d.Status != TaskPending || d.Reason != opReasonRetry {
				continue
			}
			sec := t.Unix()
			if g := groups[goal]; g != nil && g.sec == sec {
				g.tasks = append(g.tasks, task)
				e := &out[goal][g.idx]
				e.Task = ""
				e.Detail = fmt.Sprintf("%d tasks: %s", len(g.tasks), strings.Join(g.tasks, ", "))
				continue
			}
			groups[goal] = &group{sec: sec, idx: len(out[goal]), tasks: []string{task}}
			out[goal] = append(out[goal], OpEntry{At: t, Action: OpRetry, Origin: OpOriginNotRecorded, Task: task})
		default:
			e := OpEntry{At: t, Action: opEventKinds[kind], Origin: OpOriginCLI, Task: task}
			switch kind {
			case "task-dropped":
				var d TaskDroppedData
				if err := json.Unmarshal([]byte(data), &d); err != nil {
					return nil, corrupt(err)
				}
				e.Detail = d.Reason
			case "task-added":
				var d TaskCreatedData
				if err := json.Unmarshal([]byte(data), &d); err != nil {
					return nil, corrupt(err)
				}
				e.Detail = d.Title
			}
			out[goal] = append(out[goal], e)
		}
	}
	if err := r.Err(); err != nil {
		return nil, fmt.Errorf("read goal interventions: %w", err)
	}
	return out, nil
}

// opActionsWithEvent are the actions counted from their own event kind (opEventKinds).
var opActionsWithEvent = func() map[string]struct{} {
	m := map[string]struct{}{}
	for _, a := range opEventKinds {
		m[a] = struct{}{}
	}
	return m
}()
