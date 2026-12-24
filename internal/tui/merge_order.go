package tui

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/waves"
)

// mergeOrderView is the merge-order overlay: the rounds of waves.Compute for one goal, the
// same data as `mill review waves --goal <goal>`.
type mergeOrderView struct {
	goal string
	doc  waves.Doc
	err  error
	ci   map[string]string // CI state by task id, from the merge items of Needs you
	wait map[string]string // "waits for ..." by task id, from the stacked merge items of Needs you
}

// mergeItems are the Needs items of s and its waiting merge items: the merge order shows the CI
// state and the wait of both.
func mergeItems(s snapshot) []needs.Item {
	items := slices.Clone(s.Needs)
	for _, it := range s.Waiting {
		items = append(items, it)
	}
	return items
}

// refresh re-reads the merge order of the shown goal.
func (v *mergeOrderView) refresh(ctx context.Context, fn func(ctx context.Context, goalID string) (waves.Doc, error), items []needs.Item) {
	v.ci = map[string]string{}
	v.wait = map[string]string{}
	for _, it := range items {
		if it.Kind == needs.KindMerge && it.CI != "" && it.CI != needs.CINone {
			v.ci[it.TaskID] = it.CI
		}
		if it.Kind == needs.KindMerge && !it.Mergeable && len(it.WaitsFor) > 0 {
			v.wait[it.TaskID] = it.What
		}
	}
	if fn == nil {
		v.doc, v.err = waves.Doc{}, fmt.Errorf("the merge order is not available in this dashboard")
		return
	}
	v.doc, v.err = fn(ctx, v.goal)
}

func (v *mergeOrderView) View(width, height int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Merge order · %s\n", v.goal)
	if v.err != nil {
		fmt.Fprintf(&b, "✗ reading the merge order failed: %v\n", v.err)
		return clip(b.String(), width, height)
	}
	if len(v.doc.Rounds) == 0 && len(v.doc.Queued) == 0 {
		b.WriteString("nothing to merge: no published PRs\n")
		return clip(b.String(), width, height)
	}
	link := map[string]string{}
	for _, r := range v.doc.Rounds {
		for _, t := range r.Tasks {
			link[t.TaskID] = t.PRURL
			if t.PRURL == "" {
				link[t.TaskID] = t.ReviewBranch
			}
		}
	}
	for i, r := range v.doc.Rounds {
		if i > 0 {
			b.WriteString("\n")
		}
		if r.Round == 1 {
			b.WriteString("Round 1 (merge now, any order)\n")
		} else {
			fmt.Fprintf(&b, "Round %d (after round %d)\n", r.Round, r.Round-1)
		}
		for _, t := range r.Tasks {
			fmt.Fprintf(&b, "  %s  %s  into %s", t.TaskID, link[t.TaskID], t.TargetBranch)
			switch {
			case !t.Mergeable:
				fmt.Fprintf(&b, "  %s", v.mfgWaits(t))
			case len(t.WaitFor) > 0:
				fmt.Fprintf(&b, "  after %s", strings.Join(t.WaitFor, ", "))
			}
			if ci := v.ci[t.TaskID]; ci != "" {
				fmt.Fprintf(&b, "  CI %s", ci)
			}
			b.WriteString("\n")
		}
	}
	if len(v.doc.Queued) > 0 {
		if len(v.doc.Rounds) > 0 {
			b.WriteString("\n")
		}
		b.WriteString("Queued approvals\n")
		for _, q := range v.doc.Queued {
			fmt.Fprintf(&b, "  %s  publishes after %s lands\n", q.TaskID, strings.Join(q.After, ", "))
		}
	}
	return clip(b.String(), width, height)
}

// mfgWaits says what a stacked PR (one not targeting the base branch) waits for: the What of
// its Needs-you item ("waits for #N (<parent>)"), else its unlanded parents.
func (v *mergeOrderView) mfgWaits(t waves.Task) string {
	if w := v.wait[t.TaskID]; w != "" {
		return w
	}
	if len(t.WaitFor) == 0 {
		return "waits for " + t.TargetBranch
	}
	return "waits for " + strings.Join(t.WaitFor, ", ")
}

// mergeGoal is the goal the operator points at: the selected goal in Goals, the goal shown in
// Tasks, or the goal of the selected Needs-you item; "" when there is none.
func (m *Model) mergeGoal() string {
	switch m.focus {
	case paneTasks:
		return m.tasks.goal
	case paneNeeds:
		_, it := m.needs.selected()
		return it.GoalID
	}
	g, _ := m.goals.selected()
	return g.ID
}

// openMergeOrder opens the merge-order view for the selected goal.
func (m *Model) openMergeOrder() {
	goal := m.mergeGoal()
	if goal == "" {
		m.cmds.note("merge order: select a goal first")
		return
	}
	m.merge.goal = goal
	m.overlay = overlayMerge
	m.merge.refresh(context.Background(), m.opts.Waves, mergeItems(m.snap))
}
