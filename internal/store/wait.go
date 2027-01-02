package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/strx"
)

// The kinds of thing a task waits on (Wait.Kind).
const (
	// WaitCommand: a queued or running command: For is the command kind (CommandGate), Head the
	// commit it is for, Ref the command id when known. Detail WaitDetailRestacked marks the gate
	// of an approved task's restacked branch.
	WaitCommand = "command"
	// WaitCIRun: the CI run of commit Head.
	WaitCIRun = "ci-run"
	// WaitPRMerge: the merge of the PR of Tasks[0].
	WaitPRMerge = "pr-merge"
	// WaitSlot: a free slot of class Ref (one of the WaitSlot* classes), Limit of them in all.
	WaitSlot = "slot"
	// WaitBudget: the budget of the task or goal Ref.
	WaitBudget = "budget"
	// WaitCombined: a combined check of the waiting task at Head with Tasks on the base tip Base;
	// Detail is the path they share.
	WaitCombined = "combined"
	// WaitBaseRed: a green CI of the base branch Ref, red at Head; Detail lists the failing tests
	// as they are shown, '' when none is named.
	WaitBaseRed = "base-red"
	// WaitParent: what For (one of the WaitFor* steps) names happens to the dependencies Tasks.
	// An empty For is a publish or a landing, whichever comes first; empty Tasks are
	// dependencies mill cannot name.
	WaitParent = "parent"
	// WaitTask: the running task Tasks[0], which shares the glob Detail, or its CI fix when For
	// is WaitForCIFix.
	WaitTask = "task"
	// WaitHold: the run is held until what Ref names (WaitHoldHost or WaitHoldReachable) works.
	WaitHold = "hold"
	// WaitBlock: what clears the task's block: For is one of the Clear* kinds and Ref its
	// reference (see BlockClear).
	WaitBlock = "block"
	// WaitPass: mill's next pass. Detail WaitDetailRestacked says the gate of the approved task's
	// restacked branch has to pass first.
	WaitPass = "pass"
	// WaitOperator: the operator; Detail is the reason. For WaitForRemote is the configuration
	// of a git remote.
	WaitOperator = "operator"
)

// waitKinds are the kinds SetWait accepts.
var waitKinds = []string{WaitCommand, WaitCIRun, WaitPRMerge, WaitSlot, WaitBudget, WaitCombined,
	WaitBaseRed, WaitParent, WaitTask, WaitHold, WaitBlock, WaitPass, WaitOperator}

// The slot classes of a WaitSlot (Wait.Ref).
const (
	WaitSlotAgents   = "agents"
	WaitSlotGates    = "gates"
	WaitSlotInFlight = "in-flight"
)

// What a WaitHold is held for (Wait.Ref).
const (
	WaitHoldHost      = "host"
	WaitHoldReachable = "reachable"
)

// What a wait is for (Wait.For).
const (
	// WaitForLand: the parents of a WaitParent land. Detail WaitDetailNoNetChange says the
	// waiting task has no net change and lands with its parent.
	WaitForLand = "land"
	// WaitForPublish: the parent is published.
	WaitForPublish = "publish"
	// WaitForPublishChanges: the published parent publishes its new changes.
	WaitForPublishChanges = "publish-changes"
	// WaitForRestack: a restack. With Base set the waiting task is moved onto that base branch;
	// with Ref set the parent Ref is restacked onto the base branch and published again;
	// otherwise the waiting task is restacked onto its parent Tasks[0].
	WaitForRestack = "restack"
	// WaitForRedo: the parent, done before, is being redone.
	WaitForRedo = "redo"
	// WaitForCIFix: the CI fix of the task of a WaitTask.
	WaitForCIFix = "ci-fix"
	// WaitForResolve: a WaitSlot for the agent that resolves a conflict with the base branch.
	WaitForResolve = "resolve"
	// WaitForRemote: a WaitOperator for the configuration of a git remote.
	WaitForRemote = "remote"
)

// Details that choose between the texts of one wait (Wait.Detail).
const (
	// WaitDetailBattery: battery mode sets the limit of a WaitSlotInFlight.
	WaitDetailBattery = "battery"
	// WaitDetailRestacked: see WaitCommand and WaitPass.
	WaitDetailRestacked = "restacked"
	// WaitDetailNoNetChange: see WaitForLand.
	WaitDetailNoNetChange = "no net change"
)

// Wait is what a task waits on, as data. Kind says which of the other fields are set.
type Wait struct {
	Kind string `json:"kind"`
	// Ref is the main reference of the kind: a command id, slot class, budget, branch or hold.
	Ref   string   `json:"ref,omitempty"`
	Tasks []string `json:"tasks,omitempty"`
	// Head is the commit the wait is about; Base the base commit or branch.
	Head string `json:"head,omitempty"`
	Base string `json:"base,omitempty"`
	For  string `json:"for,omitempty"`
	// Detail and Limit only explain the wait; they are not part of its Key.
	Detail string `json:"detail,omitempty"`
	Limit  int    `json:"limit,omitempty"`
}

// IsZero reports whether w is no wait at all.
func (w Wait) IsZero() bool { return w.Equal(Wait{}) }

// Equal reports whether w and o are the same wait with the same detail and limit.
func (w Wait) Equal(o Wait) bool {
	return w.Kind == o.Kind && w.Ref == o.Ref && slices.Equal(w.Tasks, o.Tasks) && w.Head == o.Head &&
		w.Base == o.Base && w.For == o.For && w.Detail == o.Detail && w.Limit == o.Limit
}

// Key identifies what w waits on: its kind and every reference, without Detail and Limit. It is
// "" for the zero wait.
func (w Wait) Key() string {
	var b strings.Builder
	b.WriteString(w.Kind)
	add := func(name, v string) {
		if v != "" {
			b.WriteString(" " + name + "=" + strconv.Quote(v))
		}
	}
	add("ref", w.Ref)
	for _, t := range w.Tasks {
		add("task", t)
	}
	add("head", w.Head)
	add("base", w.Base)
	add("for", w.For)
	return b.String()
}

// Text is the sentence mill shows for w, "" for the zero wait. It is the only renderer of a
// live wait.
func (w Wait) Text() string {
	tasks := strings.Join(w.Tasks, ", ")
	switch w.Kind {
	case "":
		return ""
	case WaitCommand:
		switch {
		case w.For == CommandGate && w.Detail == WaitDetailRestacked:
			return waitingForGate
		case w.For == CommandGate:
			return fmt.Sprintf("its head %s is re-gated; it is re-published when the gate ends", strx.Short(w.Head))
		case w.Head == "":
			return fmt.Sprintf("waits for its %s command", w.For)
		}
		return fmt.Sprintf("waits for its %s command at %s", w.For, strx.Short(w.Head))
	case WaitCIRun:
		return "CI running at " + strx.Short(w.Head)
	case WaitPRMerge:
		return fmt.Sprintf("waits for %s to land", tasks)
	case WaitSlot:
		return w.slotText()
	case WaitBudget:
		return "its budget"
	case WaitCombined:
		return fmt.Sprintf("waits for a combined check with %s (both change %s)", tasks, w.Detail)
	case WaitBaseRed:
		failing := w.Detail
		if failing == "" {
			failing = "its checks"
		}
		return fmt.Sprintf("base branch red: %s at %s fails %s; starts when it is green", w.Ref, strx.ShortN(w.Head, 7), failing)
	case WaitParent:
		return w.parentText(tasks)
	case WaitTask:
		if w.For == WaitForCIFix {
			return fmt.Sprintf("waiting: CI fix of %s takes the next agent slot", tasks)
		}
		return fmt.Sprintf("waiting: shares %s with %s (running)", w.Detail, tasks)
	case WaitHold:
		switch w.Ref {
		case WaitHoldHost:
			return "waiting for the host to work"
		case WaitHoldReachable:
			return "waiting for the API and origin to be reachable"
		}
		return "waiting for the hold of the run to end: " + w.Ref
	case WaitBlock:
		return w.blockText()
	case WaitPass:
		if w.Detail == WaitDetailRestacked {
			return waitingForGate
		}
		return waitingForPass
	case WaitOperator:
		if w.For == WaitForRemote {
			return "publishes when a remote is configured; run `mill sync` then"
		}
		return "the operator: " + w.Detail
	}
	// A newer mill wrote a kind this one does not know.
	return "waiting: " + w.Key()
}

// slotText is the Text of a WaitSlot.
func (w Wait) slotText() string {
	switch w.Ref {
	case WaitSlotAgents:
		if w.For == WaitForResolve {
			return "conflicts with the base branch and waits for a free agent slot (max_parallel) to resolve it"
		}
		return fmt.Sprintf("waiting for a free agent slot (max_parallel = %d)", w.Limit)
	case WaitSlotGates:
		return "a gate slot"
	case WaitSlotInFlight:
		switch {
		case w.Detail != WaitDetailBattery:
			return fmt.Sprintf("waiting: max_in_flight = %d tasks started", w.Limit)
		case w.Limit > 1:
			return fmt.Sprintf("waiting: on battery, %d agents at a time", w.Limit)
		}
		return "waiting: on battery, one agent at a time"
	}
	return fmt.Sprintf("waiting for a free slot (%s)", w.Ref)
}

// parentText is the Text of a WaitParent on tasks, its Tasks joined.
func (w Wait) parentText(tasks string) string {
	switch w.For {
	case WaitForLand:
		switch {
		case w.Detail == WaitDetailNoNetChange:
			return fmt.Sprintf("lands when %s lands: it has no net change", tasks)
		case len(w.Tasks) == 0:
			return "publishes when its other dependencies land; run `mill sync` after merging them"
		case len(w.Tasks) == 1:
			return fmt.Sprintf("publishes when %s lands; run `mill sync` after merging it", tasks)
		}
		return fmt.Sprintf("publishes when %s land; run `mill sync` after merging them", tasks)
	case WaitForPublish:
		return fmt.Sprintf("publishes when %s is published", tasks)
	case WaitForPublishChanges:
		return fmt.Sprintf("publishes when %s publishes its new changes", tasks)
	case WaitForRestack:
		switch {
		case w.Base != "":
			return fmt.Sprintf("publishes when `mill sync` moves it onto %s", w.Base)
		case w.Ref != "":
			return fmt.Sprintf("publishes after %s is restacked onto the base branch and published again (`mill sync` or `mill keep` restack it): %s lacks a landed dependency", w.Ref, w.Ref)
		}
		return fmt.Sprintf("publishes after `mill sync` or `mill keep` restacks it onto %s", tasks)
	case WaitForRedo:
		return fmt.Sprintf("waiting for %s to be published again", tasks)
	}
	if len(w.Tasks) == 0 {
		return "publishes when its dependencies are published or landed"
	}
	return fmt.Sprintf("publishes when %s is published or lands", tasks)
}

// blockText is the Text of a WaitBlock.
func (w Wait) blockText() string {
	switch w.For {
	case ClearTaskLands, ClearGoalLands:
		return fmt.Sprintf("clears when %s lands", w.Ref)
	case ClearReachable:
		return "clears when the API and origin are reachable"
	case ClearBaseMoved:
		if w.Ref == "" {
			return "clears when the base branch moves"
		}
		return "clears when the base branch moves past " + w.Ref
	case ClearCIGreen:
		return fmt.Sprintf("clears when CI at %s passes", strx.Short(w.Ref))
	case ClearHostWorks:
		return "clears when the host works again"
	case ClearSlept:
		return "clears once the machine is awake"
	case ClearOperator:
		return "waits for the operator"
	}
	return fmt.Sprintf("waits for the operator (unknown condition %s)", w.For)
}

// decodeWait reads the tasks.wait column of task id, nil when it is ”.
func decodeWait(id, raw string) (*Wait, error) {
	if raw == "" {
		return nil, nil
	}
	var w Wait
	err := json.Unmarshal([]byte(raw), &w)
	if err == nil && w.Kind == "" {
		err = errors.New("it has no kind")
	}
	if err != nil {
		return nil, fmt.Errorf("task %s: corrupt wait %q: %w; check the mill database", id, raw, err)
	}
	return &w, nil
}

// SetWait records what task id waits on (Task.Wait, and Task.WaitReason as its Text) while the
// task is pending, published, ci-green, ci-red or mergeable; a zero w clears it. It writes only when the
// value differs, appends no event and leaves updated_at alone, as the task itself does not
// change. A task in another status is left as it is, without an error.
func (s *Store) SetWait(ctx context.Context, id string, w Wait) error {
	raw := ""
	if !w.IsZero() {
		if !slices.Contains(waitKinds, w.Kind) {
			return fmt.Errorf("set wait of task %s: unknown kind %q; use one of %s", id, w.Kind, strings.Join(waitKinds, ", "))
		}
		b, err := json.Marshal(w)
		if err != nil {
			return fmt.Errorf("set wait of task %s: %w", id, err)
		}
		raw = string(b)
	}
	var status, cur string
	var repo Repo
	err := s.db.QueryRowContext(ctx, `SELECT status, wait, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &cur, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("set wait of task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("set wait of task %s: %w; check that the mill database is readable and retry", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	if status != TaskPending && !IsPublished(status) {
		return nil
	}
	if cur == raw {
		return nil
	}
	// The status is checked again: the task may have started or landed since it was read.
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET wait = ?
		WHERE id = ? AND status IN (?, ?, ?, ?, ?) AND wait <> ?`,
		raw, id, TaskPending, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable, raw); err != nil {
		return fmt.Errorf("set wait of task %s: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}

// clearWaitsTx clears the wait of every task of the store's repository: the run that recorded
// it is gone. It clears the wait_reason column an older mill reads too.
func (s *Store) clearWaitsTx(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET wait_reason = '', wait = '' WHERE (wait_reason <> '' OR wait <> '') AND `+s.repoCond("repo_root"),
		s.repoArgs()...); err != nil {
		return fmt.Errorf("clear the wait reasons: %w", err)
	}
	return nil
}
