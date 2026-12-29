// Package goalstatus derives the status an operator sees for a goal from its live work.
package goalstatus

import (
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// Shown returns the status and reason to show for goal g. claims are the live task claims by
// task id; served says a live `mill run` serves the goal. Draft, done, landed and dropped goals
// are shown as stored. For the others the live work wins over the stored status.
func Shown(g store.Goal, tasks []store.Task, claims map[string]store.TaskClaim, served bool) (status, reason string) {
	switch g.Status {
	case store.GoalApproved, store.GoalRunning, store.GoalBlocked:
	default:
		return g.Status, g.Reason
	}
	var blocked []string
	claimed, unsettled := false, false
	for _, t := range tasks {
		if _, ok := claims[t.ID]; ok {
			claimed = true
		}
		if t.Status == store.TaskBlocked {
			blocked = append(blocked, t.ID+" blocked")
		}
		if !store.Finished(t.Status) {
			unsettled = true
		}
	}
	switch {
	case claimed:
		return store.GoalRunning, strings.Join(blocked, ", ")
	case len(blocked) > 0:
		if g.Reason != "" {
			return store.GoalBlocked, g.Reason
		}
		return store.GoalBlocked, blocked[0]
	case served && unsettled:
		return store.GoalRunning, ""
	case g.Status == store.GoalBlocked || g.Status == store.GoalRunning:
		return store.GoalApproved, ""
	}
	return g.Status, g.Reason
}
