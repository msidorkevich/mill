package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// ciReruns lists the tasks whose failed CI the pass made run again: it re-published them while
// the latest CI result of their published commit was a failure, whichever pass or command
// recorded it. A task the fixer changed counts only when the pass acted on that failure with a
// restack or a re-publish (CIStaleBaseEvent, CIRepublishedEvent).
func (k *keeper) ciReruns(ctx context.Context) ([]string, error) {
	var ids []string
	shas := map[string][]string{} // the commits each task was re-published at
	for _, p := range slices.Concat(k.res.Sync.Republished, k.res.Republished) {
		if shas[p.TaskID] == nil {
			ids = append(ids, p.TaskID)
		}
		shas[p.TaskID] = append(shas[p.TaskID], p.SHA)
	}
	var out []string
	for _, id := range ids {
		evs, err := k.Store.TaskEvents(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read the events of %s to see whether its CI runs again: %w", id, err)
		}
		rerun, err := ciRerun(evs, shas[id], slices.Contains(k.res.Fixed, id))
		if err != nil {
			return nil, fmt.Errorf("%s: %w; check the mill database", id, err)
		}
		if rerun {
			out = append(out, id)
		}
	}
	return out, nil
}

// ciRerun reports whether one of the pass's re-publishes of a task, at the commits shas,
// replaced a published commit whose CI had failed. evs are the task's events; fixed says that
// the fixer changed the task during the pass.
func ciRerun(evs []store.Event, shas []string, fixed bool) (bool, error) {
	type publication struct {
		sha   string
		rerun bool
	}
	var pubs []publication
	var published string // the commit published last
	var ciSeq int64      // the latest CI result: its event, commit and state
	var ciSHA, ciState string
	acted := false // the keeper restacked or re-published the task for that result
	for _, e := range evs {
		switch e.Kind {
		case cistatus.Event, CIStaleBaseEvent, CIRepublishedEvent, "task-published":
		default:
			continue
		}
		var d struct {
			Seq   int64  `json:"seq"`
			SHA   string `json:"sha"`
			State string `json:"state"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt %s event %d: %w", e.Kind, e.Seq, err)
		}
		switch e.Kind {
		case cistatus.Event:
			ciSeq, ciSHA, ciState, acted = e.Seq, d.SHA, d.State, false
		case "task-published":
			failed := ciState == "failure" && d.SHA != ciSHA && (ciSHA == published || acted)
			pubs = append(pubs, publication{sha: d.SHA, rerun: failed && (acted || !fixed)})
			published = d.SHA
		default:
			acted = acted || d.Seq == ciSeq
		}
	}
	// The pass's publications are the last ones at its commits: an older one may have had the
	// same commit.
	left := len(shas)
	for _, p := range slices.Backward(pubs) {
		if left == 0 {
			break
		}
		if !slices.Contains(shas, p.sha) {
			continue
		}
		if p.rerun {
			return true, nil
		}
		left--
	}
	return false, nil
}
