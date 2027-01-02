package nowrun

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// group is the state a row is listed under.
type group int

// The groups, in the order Rows lists them.
const (
	groupRunning  group = iota
	groupQueued         // queued commands that wait only for a slot of a full class
	groupClears         // waits that end without a person
	groupNeedsYou       // waits that only a person ends
	groupCount
)

// groupTitles are the titles of the header lines.
var groupTitles = [groupCount]string{"Running", "Queued for a slot", "Blocked, clears by itself", "Needs you"}

// fullClass matches why a queued command waits when only its slot class is full, as
// store.QueuedCommandWaits says it, which has no typed form: the class, used and limit.
var fullClass = regexp.MustCompile(`^its slot class is full \((\S+) (\d+) of (\d+)\)$`)

// groupOf is the group of r. That of a wait follows from its kind and whether it is dead alone.
func groupOf(r Row) group {
	switch r.Kind {
	case KindWait:
		return waitGroup(r.Wait.Kind, r.Dead)
	case KindCommand, KindAgent:
		if !queuedCommand(r) {
			return groupRunning
		}
		if fullClass.MatchString(r.Waits) {
			return groupQueued
		}
		return groupClears // another command of its task, a claim or the executor's next look
	}
	return groupRunning
}

// queuedCommand reports whether r is the row of a queued command, an agent one included.
func queuedCommand(r Row) bool {
	switch r.Kind {
	case KindCommand:
		return r.State == store.CommandQueued
	case KindAgent:
		return r.CommandState == store.CommandQueued
	}
	return false
}

// waitGroup is the group of a wait of kind. A kind this mill does not know needs the operator, as
// nothing shows that it ends by itself.
func waitGroup(kind string, dead bool) group {
	if dead {
		return groupNeedsYou
	}
	switch kind {
	case store.WaitParent, store.WaitTask, store.WaitCombined, store.WaitBaseRed, store.WaitHold, store.WaitPass,
		store.WaitCommand, store.WaitSlot, store.WaitCIRun:
		return groupClears
	}
	return groupNeedsYou
}

// arrange returns rows by group, each non-empty group after its header row: what runs oldest
// first, what is queued for a slot in start order and numbered, the rest by task id. rows lists
// the commands in queue order, each step right after its command.
func arrange(ctx context.Context, s *store.Store, rows []Row) ([]Row, error) {
	self := ownerPrefix(store.NewClaimer("running now").Owner)
	for i, r := range rows {
		if r.Holder != "" && ownerPrefix(r.Holder) == self {
			rows[i].Holder = ""
		}
	}
	groups := split(rows)
	busy := map[string]bool{}
	for _, u := range groups[groupRunning] {
		busy[u[0].TaskID] = true
	}
	for _, u := range groups[groupNeedsYou] {
		u[0].Busy = busy[u[0].TaskID]
	}
	slices.SortStableFunc(groups[groupRunning], func(a, b []Row) int { return a[0].Since.Compare(b[0].Since) })
	if err := startOrder(ctx, s, groups[groupQueued]); err != nil {
		return nil, err
	}
	byTask := func(a, b []Row) int { return strings.Compare(a[0].TaskID, b[0].TaskID) }
	slices.SortStableFunc(groups[groupClears], byTask)
	slices.SortStableFunc(groups[groupNeedsYou], byTask)
	for i, u := range groups[groupQueued] {
		u[0].Position = i + 1
	}
	return join(groups), nil
}

// Filter returns the rows of rows, as Rows lists them, for which keep is true, each group that
// still has rows under a header that counts only those. A queued command keeps its place among
// all that wait for a slot. keep is not asked about header rows.
func Filter(rows []Row, keep func(Row) bool) []Row {
	var kept []Row
	for _, r := range rows {
		if r.Kind != KindHeader && keep(r) {
			kept = append(kept, r)
		}
	}
	return join(split(kept))
}

// split returns rows, which has no header rows, by group and in units: a row with the rows that
// belong to it, as a command and its step stay together.
func split(rows []Row) [groupCount][][]Row {
	var groups [groupCount][][]Row
	for _, r := range rows {
		g := groupOf(r)
		if n := len(groups[g]); n > 0 && isStep(r) {
			groups[g][n-1] = append(groups[g][n-1], r)
			continue
		}
		groups[g] = append(groups[g], []Row{r})
	}
	return groups
}

// join lists the units of groups, each non-empty group after its header row.
func join(groups [groupCount][][]Row) []Row {
	var out []Row
	for g, units := range groups {
		if len(units) == 0 {
			continue
		}
		title := fmt.Sprintf("%s (%d)", groupTitles[g], len(units))
		if group(g) == groupQueued {
			title += ": " + fullClasses(units)
		}
		out = append(out, Row{Kind: KindHeader, What: title})
		for _, u := range units {
			out = append(out, u...)
		}
	}
	return out
}

// isStep reports whether r is the row of the step of the running command before it.
func isStep(r Row) bool { return r.step }

// ownerPrefix is the part of a claim owner that names its process: all but the last nonce.
func ownerPrefix(owner string) string { return owner[:strings.LastIndex(owner, "-")+1] }

// fullClasses names each full slot class of the queued units once, e.g. "gates 2 of 2 in use".
func fullClasses(units [][]Row) string {
	var out []string
	for _, u := range units {
		m := fullClass.FindStringSubmatch(u[0].Waits)
		if c := fmt.Sprintf("%s %s of %s in use", m[1], m[2], m[3]); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return strings.Join(out, ", ")
}

// startOrder sorts the queued units, which are in queue order, as store.ClaimCommand takes them
// (CQ4): commands with a priority and those of verified or published tasks go first.
func startOrder(ctx context.Context, s *store.Store, units [][]Row) error {
	if len(units) == 0 {
		return nil
	}
	cmds, err := s.CommandQueue(ctx)
	if err != nil {
		return err
	}
	first := map[int64]bool{} // by command id
	for _, c := range cmds {
		if c.Priority > 0 {
			first[c.ID] = true
		}
	}
	for _, u := range units {
		r := u[0]
		if r.TaskID == "" {
			continue
		}
		t, err := s.GetTask(ctx, r.TaskID)
		if err != nil {
			return fmt.Errorf("read task %s for when its %s starts: %w", r.TaskID, r.What, err)
		}
		if t.Status == store.TaskVerified || store.IsPublished(t.Status) {
			first[r.commandID] = true
		}
	}
	rank := func(u []Row) int {
		if first[u[0].commandID] {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(units, func(a, b []Row) int { return rank(a) - rank(b) })
	return nil
}

// waitLine is what the line of wait row r says after its task id: what ends the wait or, when
// only a person does, what to do.
func waitLine(r Row) string {
	if r.Dead {
		return r.Waits // what is waited for and why it will not come
	}
	if r.Wait.Kind == "" {
		return "waiting: " + strings.TrimPrefix(r.Waits, "waiting: ")
	}
	if waitGroup(r.Wait.Kind, false) == groupNeedsYou {
		return todo(r)
	}
	return "until " + until(r.Wait)
}

// todo says what the operator does about the live wait of r.
func todo(r Row) string {
	w := r.Wait
	if r.Busy && r.State == store.TaskBlocked { // its claim refuses a grant or a retry
		return fmt.Sprintf("blocked, %s; something runs on it now: act when that ends", w.Text())
	}
	switch w.Kind {
	case store.WaitBudget:
		if w.Ref != "" && w.Ref != r.TaskID { // a goal's budget, which a grant does not raise
			return fmt.Sprintf("raise [budget.goal] of %s in .mill/config.toml, then run: mill task retry %s", w.Ref, r.TaskID)
		}
		return "grant budget: mill task grant " + r.TaskID
	case store.WaitBlock:
		return fmt.Sprintf("blocked, %s; to go on before that: mill task retry %s", w.Text(), r.TaskID)
	case store.WaitPRMerge:
		return "merge the PR of " + strings.Join(w.Tasks, ", ")
	case store.WaitOperator:
		switch {
		case w.For == store.WaitForRemote:
			return "configure a git remote, then run: mill sync"
		case r.State == store.TaskBlocked:
			return fmt.Sprintf("blocked: %s; resolve it, then run: mill task retry %s", w.Detail, r.TaskID)
		}
		return fmt.Sprintf("%s; see: mill task show %s", w.Detail, r.TaskID)
	}
	return fmt.Sprintf("this mill does not know what it waits for (%s): update mill", w.Key())
}

// until says what ends the live wait w, which needs no person, as it reads after "until".
func until(w store.Wait) string {
	tasks := strings.Join(w.Tasks, ", ")
	switch w.Kind {
	case store.WaitParent:
		return untilParent(w, tasks)
	case store.WaitTask:
		if w.For == store.WaitForCIFix {
			return fmt.Sprintf("the CI fix of %s has taken the next agent slot", tasks)
		}
		return fmt.Sprintf("%s stops running (shares %s)", tasks, w.Detail)
	case store.WaitCombined:
		return fmt.Sprintf("a combined check with %s passes (both change %s)", tasks, w.Detail)
	case store.WaitBaseRed:
		failing := w.Detail
		if failing == "" {
			failing = "its checks"
		}
		return fmt.Sprintf("the base branch %s is green (at %s it fails %s)", w.Ref, strx.ShortN(w.Head, 7), failing)
	case store.WaitHold:
		switch w.Ref {
		case store.WaitHoldHost:
			return "the host works again"
		case store.WaitHoldReachable:
			return "the API and origin are reachable"
		}
		return "the hold of the run ends: " + w.Ref
	case store.WaitPass:
		if w.Detail == store.WaitDetailRestacked {
			return "the gate of its restacked branch passes"
		}
		return "mill's next pass"
	case store.WaitCommand:
		if w.Head == "" {
			return fmt.Sprintf("its %s command ends", w.For)
		}
		return fmt.Sprintf("its %s command at %s ends", w.For, strx.Short(w.Head))
	case store.WaitCIRun:
		return fmt.Sprintf("the CI at %s ends", strx.Short(w.Head))
	case store.WaitSlot:
		return untilSlot(w)
	}
	return w.Key()
}

// untilParent is until for a WaitParent on tasks, its Tasks joined.
func untilParent(w store.Wait, tasks string) string {
	is, lands := "is", "lands"
	if len(w.Tasks) != 1 {
		is, lands = "are", "land"
	}
	if tasks == "" {
		tasks = "its dependencies"
	}
	switch w.For {
	case store.WaitForLand:
		if w.Detail == store.WaitDetailNoNetChange {
			return fmt.Sprintf("%s %s (it has no net change and lands with it)", tasks, lands)
		}
		return tasks + " " + lands
	case store.WaitForPublish:
		return fmt.Sprintf("%s %s published", tasks, is)
	case store.WaitForPublishChanges:
		return fmt.Sprintf("the new changes of %s are published", tasks)
	case store.WaitForRestack:
		switch {
		case w.Base != "":
			return "mill keep or mill sync moves it onto " + w.Base
		case w.Ref != "":
			return fmt.Sprintf("%s is restacked onto the base branch and published again", w.Ref)
		}
		return "mill keep or mill sync restacks it onto " + tasks
	case store.WaitForRedo:
		return fmt.Sprintf("%s %s published again", tasks, is)
	}
	return fmt.Sprintf("%s %s published or %s", tasks, is, lands)
}

// untilSlot is until for a WaitSlot.
func untilSlot(w store.Wait) string {
	switch w.Ref {
	case store.WaitSlotAgents:
		if w.For == store.WaitForResolve {
			return "an agent slot is free to resolve its conflicts with the base branch (max_parallel)"
		}
		return fmt.Sprintf("an agent slot is free (max_parallel = %d)", w.Limit)
	case store.WaitSlotGates:
		return "a gate slot is free"
	case store.WaitSlotInFlight:
		if w.Detail == store.WaitDetailBattery {
			return fmt.Sprintf("a running agent ends (on battery, %d at a time)", w.Limit)
		}
		return fmt.Sprintf("a started task ends (max_in_flight = %d)", w.Limit)
	}
	return fmt.Sprintf("a slot is free (%s)", w.Ref)
}
