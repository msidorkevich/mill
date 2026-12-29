package cistatus

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// RecordIfChanged records st, the status a status hook reported for taskID at published head
// sha, as a ci-status event when it differs from the task's latest record (see unchanged), and
// makes the task ci-green or ci-red when the recorded state is final and sha is still its
// published head. It reports whether it recorded an event, also when setting the task's status
// then failed; an unchanged status records nothing.
func RecordIfChanged(ctx context.Context, s *store.Store, taskID, sha string, st hook.Status) (bool, error) {
	rec, found, err := Latest(ctx, s, taskID)
	if err != nil {
		return false, err
	}
	if found && unchanged(rec, sha, st) {
		return false, nil
	}
	checks := st.Checks
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	goalID, _ := store.SplitTaskID(taskID)
	if _, err := s.AppendEvent(ctx, Event, goalID, taskID, eventData(sha, st, checks)); err != nil {
		return false, fmt.Errorf("record the CI status %s of %s: %w", st.State, taskID, err)
	}
	if _, err := setStatus(ctx, s, taskID, sha, st.State); err != nil {
		return true, err
	}
	return true, nil
}

// unchanged reports whether st at sha equals latest record rec in sha, state, draft flag,
// mergeability and checks. The checks are compared as a multiset of (name, state, cancelled),
// so their order, url, summary and log do not count. A record whose checks are missing or
// cannot be read never equals st.
func unchanged(rec Record, sha string, st hook.Status) bool {
	if rec.SHA != sha || rec.State != st.State || rec.Mergeable != st.ForgeMergeable() {
		return false
	}
	draft, known := st.DraftKnown()
	if (rec.Draft != nil) != known {
		return false
	}
	if rec.Draft != nil && *rec.Draft != draft {
		return false
	}
	return !rec.checksUnread && sameChecks(rec.Checks, st.Checks)
}

// sameChecks reports whether a and b hold the same checks by name, state and cancelled mark,
// in any order.
func sameChecks(a, b []hook.StatusCheck) bool {
	if len(a) != len(b) {
		return false
	}
	type key struct{ name, state, cancelled string }
	count := make(map[key]int, len(a))
	for _, c := range a {
		count[key{c.Name, c.State, c.Cancelled}]++
	}
	for _, c := range b {
		k := key{c.Name, c.State, c.Cancelled}
		if count[k] == 0 {
			return false
		}
		count[k]--
	}
	return true
}

// eventData is the data of the ci-status event for st at sha. draft is left out when unknown.
func eventData(sha string, st hook.Status, checks []hook.StatusCheck) map[string]any {
	d := map[string]any{"sha": sha, "state": st.State, "url": st.URL, "checks": checks,
		"mergeable": st.ForgeMergeable()}
	if draft, known := st.DraftKnown(); known {
		d["draft"] = draft
	}
	return d
}

// setStatus makes taskID ci-green or ci-red from the recorded CI state of commit sha and
// reports whether its status changed. The store leaves the task alone when state is not final
// or sha is not its published head.
func setStatus(ctx context.Context, s *store.Store, taskID, sha, state string) (bool, error) {
	changed, err := s.SetCIStatus(ctx, taskID, sha, state)
	if err != nil {
		return false, fmt.Errorf("set the status of %s from its recorded CI %s: %w", taskID, state, err)
	}
	return changed, nil
}

// ApplyRecorded makes every published task (of goal when set) ci-green or ci-red from the
// newest final CI result already recorded for its published head, in publish order, and returns
// the tasks whose status changed. It runs no hook. It goes on after a task it cannot read or
// set: the changed tasks are returned with the joined *TaskErrors (see ReportFailures). A
// cancelled ctx ends it at once.
func ApplyRecorded(ctx context.Context, s *store.Store, goal string) (changed []string, err error) {
	ids, errs, err := publishedTasks(ctx, s, goal)
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		ok, err := applyRecorded(ctx, s, id)
		if err != nil {
			errs = append(errs, &TaskError{TaskID: id, Err: err})
			if ctx.Err() != nil {
				break
			}
			continue
		}
		if ok {
			changed = append(changed, id)
		}
	}
	return changed, errors.Join(errs...)
}

// applyRecorded is ApplyRecorded for published task id.
func applyRecorded(ctx context.Context, s *store.Store, id string) (bool, error) {
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s for its CI status: %w", id, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != Event {
			continue
		}
		rec, err := decode(evs[i], id)
		if err != nil {
			return false, err
		}
		if rec.SHA == br.PublishedSHA && final(rec.State) {
			return setStatus(ctx, s, id, rec.SHA, rec.State)
		}
	}
	return false, nil
}
