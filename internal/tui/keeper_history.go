package tui

import (
	"context"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// keeperHistoryLines is the most lines the Keeper history shows; keeperHistoryRead is how many
// actions are read per goal to fill them (grouping merges several actions into one line).
const (
	keeperHistoryLines = 8
	keeperHistoryRead  = 4 * keeperHistoryLines
)

// readKeeperActions reads the recent keeper actions of each of goals. On an error it returns
// prev and the error.
func readKeeperActions(ctx context.Context, opts Options, goals []store.Goal, prev map[string][]store.KeeperAction) (map[string][]store.KeeperAction, error) {
	out := map[string][]store.KeeperAction{}
	for _, g := range goals {
		acts, err := opts.Store.RecentKeeperActions(ctx, g.ID, keeperHistoryRead)
		if err != nil {
			return prev, err
		}
		out[g.ID] = acts
	}
	return out, nil
}

// keeperHistory returns the "Keeper" history of goal: a heading and up to keeperHistoryLines
// lines, newest first, "15:04 text" in the location of now. Actions of the same kind in the same
// minute make one line. A read error is one ✗ row; no actions give no rows.
func keeperHistory(snap snapshot, goal string, now time.Time) []string {
	if snap.KeeperActionsErr != nil {
		return []string{"✗ reading keeper actions failed: " + snap.KeeperActionsErr.Error()}
	}
	type group struct {
		minute  time.Time
		kind    string
		reason  string
		actions []store.KeeperAction // newest first
	}
	var groups []group
	for _, a := range snap.KeeperActions[goal] {
		minute := a.At.In(now.Location()).Truncate(time.Minute)
		merged := false
		for i := range groups {
			if groups[i].minute.Equal(minute) && groups[i].kind == a.Kind && groups[i].reason == a.Reason {
				groups[i].actions = append(groups[i].actions, a)
				merged = true
				break
			}
		}
		if merged {
			continue
		}
		groups = append(groups, group{minute, a.Kind, a.Reason, []store.KeeperAction{a}})
	}
	if len(groups) == 0 {
		return nil
	}
	if len(groups) > keeperHistoryLines {
		groups = groups[:keeperHistoryLines]
	}
	// latest maps each task to the kind of its newest action, so a CI fix start that is still
	// the newest action of its task reads as running.
	latest := map[string]string{}
	for _, a := range snap.KeeperActions[goal] {
		if _, ok := latest[a.TaskID]; !ok {
			latest[a.TaskID] = a.Kind
		}
	}
	rows := []string{"Keeper"}
	for _, g := range groups {
		rows = append(rows, "  "+g.minute.Format("15:04")+" "+keeperActionText(g.kind, g.actions, latest))
	}
	return rows
}

// keeperActionText describes actions (newest first, all of kind) in one phrase. latest maps a
// task id to the kind of that task's newest action.
func keeperActionText(kind string, actions []store.KeeperAction, latest map[string]string) string {
	// Subjects in the order the actions happened, each once.
	var subjects []string
	seen := map[string]bool{}
	for i := len(actions) - 1; i >= 0; i-- {
		s := keeperSubject(actions[i])
		if !seen[s] {
			seen[s] = true
			subjects = append(subjects, s)
		}
	}
	list := strings.Join(subjects, ", ")
	switch kind {
	case store.KeeperActionCIRed:
		// Checks of all the actions, in the order they happened, each once.
		var checks []string
		seenCheck := map[string]bool{}
		for i := len(actions) - 1; i >= 0; i-- {
			for _, c := range actions[i].Checks {
				if !seenCheck[c] {
					seenCheck[c] = true
					checks = append(checks, c)
				}
			}
		}
		names := "checks"
		if len(checks) > 0 {
			names = strings.Join(checks, ", ")
		}
		at := ""
		if len(subjects) > 1 {
			at = " for " + list
		}
		if d := actions[0].Detail; d != "" {
			return "CI red at " + d[:min(8, len(d))] + at + ": " + names
		}
		return "CI red" + at + ": " + names
	case store.KeeperActionCIRerun:
		// The failed tests of all the actions, in the order they happened, each once.
		var tests []string
		seenTest := map[string]bool{}
		for i := len(actions) - 1; i >= 0; i-- {
			for _, c := range actions[i].Checks {
				if !seenTest[c] {
					seenTest[c] = true
					tests = append(tests, c)
				}
			}
		}
		names := "checks"
		if len(tests) > 0 {
			names = strings.Join(tests, ", ")
		}
		switch actions[0].Reason {
		case store.CIRerunReasonUnreachable:
			return "CI red on " + names + ", not reachable from this change: re-running CI"
		case store.CIRerunReasonKnownFlaky:
			return "CI red on " + names + ", known flaky: re-running CI"
		case store.CIRerunReasonCancelled:
			return "CI run cancelled (" + names + "): re-running CI"
		case store.CIRerunReasonFixNothing:
			return "re-running CI after the fixer found nothing"
		}
		return "CI red on " + names + ": re-running CI"
	case store.KeeperActionCIStaleBase:
		target := ""
		if d := actions[0].Detail; d != "" {
			target = " (" + d[:min(8, len(d))] + ")"
		}
		return "re-testing " + list + " on the new master" + target
	case store.KeeperActionCIFixFailed:
		if d := actions[0].Detail; d != "" {
			return "CI fix failed for " + list + ": " + d
		}
		return "CI fix failed for " + list
	case store.KeeperActionRestacked:
		onto := ""
		if d := actions[0].Detail; d != "" {
			onto = " onto " + d[:min(8, len(d))]
		}
		return fmt.Sprintf("restacked %d%s", len(subjects), onto)
	case store.KeeperActionRepublished:
		return "re-published " + list
	case store.KeeperActionGateReused:
		return "gate reused for " + list
	case store.KeeperActionGateDeferred:
		return "gate deferred to CI for " + list
	case store.KeeperActionMarkedReady:
		return "marked ready " + list
	case store.KeeperActionLanded:
		return "landed " + list
	case store.KeeperActionCIFixStarted:
		// A subject whose newest action is this start is still running; the others have moved on.
		var running, started []string
		seenSubject := map[string]bool{}
		for i := len(actions) - 1; i >= 0; i-- {
			s := keeperSubject(actions[i])
			if seenSubject[s] {
				continue
			}
			seenSubject[s] = true
			if latest[actions[i].TaskID] == store.KeeperActionCIFixStarted {
				running = append(running, s)
			} else {
				started = append(started, s)
			}
		}
		var parts []string
		if len(running) > 0 {
			parts = append(parts, "CI fix running for "+strings.Join(running, ", "))
		}
		if len(started) > 0 {
			parts = append(parts, "CI fix started for "+strings.Join(started, ", "))
		}
		return strings.Join(parts, "; ")
	case store.KeeperActionCIFixFinished:
		return "CI fix finished for " + list
	}
	return kind + " " + list
}

// keeperSubject names what an action is about: its PR as #number, else its task id.
func keeperSubject(a store.KeeperAction) string {
	if a.PR != "" {
		if n := path.Base(a.PR); n != "" && strings.Trim(n, "0123456789") == "" {
			return "#" + n
		}
	}
	if a.TaskID != "" {
		return a.TaskID
	}
	return "?"
}
