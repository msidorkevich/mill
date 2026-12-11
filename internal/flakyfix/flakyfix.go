// Package flakyfix proposes the goals that fix flaky tests: a test that failed in a gate and
// passed when it was run again gets one draft goal, which stays the only one until it lands,
// is discarded or has all its tasks dropped.
package flakyfix

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// TaskID is the id of a fix goal's task within its goal.
const TaskID = "fix-flaky-test"

// titleRunes caps the length of a flaky command in a title.
const titleRunes = 80

// Seen is a flake: what was flaky, and where.
type Seen struct {
	TaskID string // the task whose gate was flaky
	Where  string // where in the task: "attempt 2", "the sync gate"
	// EventSeq is the gate-flaky event that records the flake; the events before it are the
	// earlier flakes.
	EventSeq int64
	Runs     []gate.FlakyRun
}

// Proposal is the result of Propose.
type Proposal struct {
	Goals []string // the goals that fix the flake, in the order of its tests, without duplicates
	New   string   // the goal among them that Propose created; "" when none
	Title string   // the title of New
}

// Propose returns the goals that fix the flaky tests of seen, and creates one draft goal for
// the tests that no open goal fixes. A command whose tests are not known is fixed as a whole.
// Call it after the gate-flaky event is recorded.
func Propose(ctx context.Context, s *store.Store, cfg config.Config, seen Seen) (Proposal, error) {
	var names []store.FlakyName
	for _, r := range seen.Runs {
		for _, n := range runNames(r) {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	if len(names) == 0 {
		return Proposal{}, nil
	}
	earlier := map[store.FlakyName]int{}
	for _, n := range names {
		c, err := s.CountGateFlaky(ctx, n, seen.EventSeq)
		if err != nil {
			return Proposal{}, err
		}
		earlier[n] = c
	}
	var p Proposal
	goals, created, err := s.ProposeFlakyFix(ctx, seen.TaskID, names, func(missing []store.FlakyName) (string, json.RawMessage, error) {
		pl := fixPlan(cfg, seen, missing, earlier)
		if err := pl.Validate(plan.Options{}); err != nil {
			return "", nil, fmt.Errorf("the plan to fix %s is not valid: %w", label(missing[0]), err)
		}
		raw, err := json.Marshal(pl)
		if err != nil {
			return "", nil, fmt.Errorf("marshal the plan to fix %s: %w", label(missing[0]), err)
		}
		p.Title = pl.Goal
		return pl.Goal, raw, nil
	})
	if err != nil {
		return Proposal{}, err
	}
	p.New = created
	for _, n := range names {
		if id := goals[n]; !slices.Contains(p.Goals, id) {
			p.Goals = append(p.Goals, id)
		}
	}
	return p, nil
}

// runNames returns what is flaky in r: its tests without their subtest part, or the command
// when no test is named.
func runNames(r gate.FlakyRun) []store.FlakyName {
	var out []store.FlakyName
	for _, t := range r.Tests {
		if strings.HasPrefix(t, "pkg:") {
			continue // a package that failed without a failing test (see gate.FailedTests)
		}
		n := store.FlakyName{Kind: store.FlakyTest, Name: topTest(t)}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if len(out) == 0 {
		out = append(out, store.FlakyName{Kind: store.FlakyCommand, Name: r.Cmd})
	}
	return out
}

// topTest returns a test's name without its subtest part.
func topTest(name string) string {
	if top, _, _ := strings.Cut(name, "/"); top != "" {
		return top
	}
	return name
}

// label names n in a title or a line of text.
func label(n store.FlakyName) string {
	if n.Kind == store.FlakyTest {
		return "the flaky test " + n.Name
	}
	cmd := []rune(strings.Join(strings.Fields(n.Name), " "))
	if len(cmd) > titleRunes {
		cmd = append(cmd[:titleRunes-1], '…')
	}
	return "the flaky command `" + string(cmd) + "`"
}

// fixPlan is the plan of the goal that fixes names, seen flaky in seen; earlier says in how
// many gates each was flaky before.
func fixPlan(cfg config.Config, seen Seen, names []store.FlakyName, earlier map[store.FlakyName]int) plan.Plan {
	title := "Fix " + label(names[0])
	if len(names) > 1 {
		title += fmt.Sprintf(" and %d more", len(names)-1)
	}
	var runs []gate.FlakyRun // the runs in which one of names failed
	var checks []string
	for _, r := range seen.Runs {
		covered := slices.DeleteFunc(runNames(r), func(n store.FlakyName) bool { return !slices.Contains(names, n) })
		if len(covered) == 0 {
			continue
		}
		runs = append(runs, r)
		cmd, ok := gate.NarrowCommand(cfg.Rerun, r.Cmd, failedCases(r, covered))
		// The gate runs check_cmd already.
		if ok && strings.TrimSpace(cmd) != strings.TrimSpace(cfg.CheckCmd) && !slices.Contains(checks, cmd) {
			checks = append(checks, cmd)
		}
	}
	t := taskspec.Spec{
		ID: TaskID, Title: title, Kind: "implement", Spec: specText(seen, names, earlier, runs), Checks: checks,
		Acceptance: []string{
			"The cause of the flaky failure is found and stated in the summary.",
			"The cause is fixed; when it is a bug in the code, the fix is in the code and not in the test.",
			"The test is not skipped or retried, and the change is more than a raised time limit.",
		},
	}
	if len(checks) == 0 {
		t.Kind = "test" // an implement task needs a check
	}
	t.ApplyDefaults()
	return plan.Plan{Goal: title, Assumptions: []string{}, Tasks: []taskspec.Spec{t}}
}

// failedCases returns the failed tests of r that covered names. A covered test without one
// (it failed in a later run) is added by its name, so that a check never leaves it out.
func failedCases(r gate.FlakyRun, covered []store.FlakyName) []gate.TestCase {
	var out []gate.TestCase
	for _, n := range covered {
		if n.Kind != store.FlakyTest {
			continue
		}
		found := false
		for _, tc := range r.Failed {
			if topTest(tc.Name) == n.Name {
				out = append(out, tc)
				found = true
			}
		}
		if !found {
			out = append(out, gate.TestCase{Name: n.Name})
		}
	}
	return out
}

// specText is the spec of the task that fixes names, which failed in runs.
func specText(seen Seen, names []store.FlakyName, earlier map[store.FlakyName]int, runs []gate.FlakyRun) string {
	var b strings.Builder
	fmt.Fprintf(&b, "A gate failed and passed when it was run again on the same code. Seen in task %s, %s.\n\nFix:\n", seen.TaskID, seen.Where)
	for _, n := range names {
		name := "the test " + n.Name
		if n.Kind == store.FlakyCommand {
			name = "the command `" + n.Name + "` (its output names no failed test)"
		}
		fmt.Fprintf(&b, "- %s. It was flaky in %d earlier gate(s) of this repository.\n", name, earlier[n])
	}
	for i, r := range gate.FlakyEventRuns(runs) {
		fmt.Fprintf(&b, "\nThe failing run of `%s`:\n", r.Command)
		if len(runs[i].Tests) > 0 {
			fmt.Fprintf(&b, "- Flaky tests: %s\n", strings.Join(runs[i].Tests, ", "))
		}
		fmt.Fprintf(&b, "- Log: %s\n- The end of its output:\n\n", r.Log)
		for _, l := range strings.Split(r.Tail, "\n") {
			fmt.Fprintf(&b, "    %s\n", l)
		}
	}
	b.WriteString("\nFind the cause of the failure and state it. A bug in the code is fixed in the code, not worked " +
		"around in the test. Do not skip the test, do not retry it and do not only raise a time limit.\n")
	return b.String()
}

// BlockReason is why a task whose gate was flaky in runs is blocked; goals are the goals that
// fix them (Proposal.Goals), none when the fix could not be proposed.
func BlockReason(runs []gate.FlakyRun, goals []string) string {
	if len(goals) == 0 {
		return RunsLabel(runs) + ": mill could not propose its fix; plan it by hand, merge it, then retry this task"
	}
	return fmt.Sprintf("%s: its fix is proposed as %s; merge it, then retry this task", RunsLabel(runs), strings.Join(goals, ", "))
}

// RunsLabel names what is flaky in runs in a block reason or a line of text.
func RunsLabel(runs []gate.FlakyRun) string {
	var names []store.FlakyName
	for _, r := range runs {
		for _, n := range runNames(r) {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	if len(names) == 0 {
		return "flaky gate"
	}
	s := "flaky test " + names[0].Name
	if names[0].Kind == store.FlakyCommand {
		cmd := strings.Join(strings.Fields(names[0].Name), " ")
		if len(cmd) > 160 {
			cmd = cmd[:157] + "..."
		}
		s = "flaky `" + cmd + "`"
	}
	if len(names) > 1 {
		s += fmt.Sprintf(" and %d more", len(names)-1)
	}
	return s
}
