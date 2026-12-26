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
		actions []store.KeeperAction // newest first
	}
	var groups []group
	for _, a := range snap.KeeperActions[goal] {
		minute := a.At.In(now.Location()).Truncate(time.Minute)
		merged := false
		for i := range groups {
			if groups[i].minute.Equal(minute) && groups[i].kind == a.Kind {
				groups[i].actions = append(groups[i].actions, a)
				merged = true
				break
			}
		}
		if merged {
			continue
		}
		groups = append(groups, group{minute, a.Kind, []store.KeeperAction{a}})
	}
	if len(groups) == 0 {
		return nil
	}
	if len(groups) > keeperHistoryLines {
		groups = groups[:keeperHistoryLines]
	}
	rows := []string{"Keeper"}
	for _, g := range groups {
		rows = append(rows, "  "+g.minute.Format("15:04")+" "+keeperActionText(g.kind, g.actions))
	}
	return rows
}

// keeperActionText describes actions (newest first, all of kind) in one phrase.
func keeperActionText(kind string, actions []store.KeeperAction) string {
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
		return "CI fix started for " + list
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
