package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// loopRetry handles task id, which just ended blocked: when its last attempt ended in a loop
// whose task-loop event names a dependency candidate, the task gains that dependency (once per
// task, see store.AddLoopDependency), goes back to pending and starts again on a branch moved
// onto the dependency's head, through the same re-prepare path as a task whose dependencies
// moved. It reports whether the task was put back to pending. A refusal leaves the task
// blocked with its reason and is logged. A returned error means mill itself failed.
func (s *Scheduler) loopRetry(bg context.Context, st *runState, id string) (bool, error) {
	dep, files, err := s.loopCandidate(bg, id)
	if err != nil || dep == "" {
		return false, err
	}
	reason := fmt.Sprintf("retry after adding dependency %s (loop)", dep)
	if err := s.Store.AddLoopDependency(bg, id, dep, files, reason); err != nil {
		switch {
		case errors.Is(err, store.ErrLoopDependencyUsed):
			s.logf("%s: loop: not retrying with dependency %s: a loop dependency was already added once; the task stays blocked", id, dep)
		case errors.Is(err, store.ErrDependencyCycle):
			s.logf("%s: loop: not retrying with dependency %s: it would create a dependency cycle (%v); the task stays blocked", id, dep, err)
		default:
			s.logf("%s: loop: not retrying with dependency %s: %v; the task stays blocked", id, dep, err)
		}
		return false, nil
	}
	s.logf("%s: loop: added dependency %s, moving onto it and retrying once", id, dep)
	st.rebase[id] = true
	return true, nil
}

// loopCandidate returns the dependency named by the latest task-loop event of task id, and
// the failing files that dependency owns, when that event comes from the task's last attempt
// (no attempt started after it). dep is empty when there is none.
func (s *Scheduler) loopCandidate(bg context.Context, id string) (dep string, files []string, err error) {
	evs, err := s.Store.TaskEvents(bg, id)
	if err != nil {
		return "", nil, fmt.Errorf("task %s: read its events to check for a loop dependency: %w", id, err)
	}
	var loop *store.Event
	var runSeq int64
	for i, e := range evs {
		switch e.Kind {
		case pipeline.LoopEvent:
			loop = &evs[i]
		case "task-status":
			var d struct {
				Status string `json:"status"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return "", nil, fmt.Errorf("task %s: corrupt status event %d: %w; check the mill database", id, e.Seq, err)
			}
			if d.Status == store.TaskRunning {
				runSeq = e.Seq
			}
		}
	}
	if loop == nil || loop.Seq < runSeq {
		return "", nil, nil
	}
	var d struct {
		Owners     map[string][]string `json:"owners"`
		Dependency string              `json:"dependency"`
	}
	if err := json.Unmarshal(loop.Data, &d); err != nil {
		return "", nil, fmt.Errorf("task %s: corrupt task-loop event %d: %w; check the mill database", id, loop.Seq, err)
	}
	if d.Dependency == "" {
		return "", nil, nil
	}
	for f, owners := range d.Owners {
		if slices.Contains(owners, d.Dependency) {
			files = append(files, f)
		}
	}
	slices.Sort(files)
	return d.Dependency, files, nil
}
