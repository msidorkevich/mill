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
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// TaskID is the id of a fix goal's task within its goal.
const TaskID = "fix-flaky-test"

// titleRunes caps the length of a flaky command in a title.
const titleRunes = 80

// Seen is a flake: what was flaky, and where. Without a TaskID it is a failure seen on the
// base branch itself, whose CI failed twice on the same tests.
type Seen struct {
	TaskID string // the task whose gate was flaky; "" for the base branch
	// Where is where in the task ("attempt 2", "the sync gate"), or, on the base branch, what
	// tells where its CI failed.
	Where string
	// EventSeq is the gate-flaky event that records the flake; the events before it are the
	// earlier flakes.
	EventSeq int64
	Runs     []gate.FlakyRun
	// Dir is the repository or the task's worktree, and Head the commit the flake was seen
	// at: they tell whether it holds a fix that has landed. Without a Head no landed fix counts.
	Dir, Head string
}

// Proposal is the result of Propose.
type Proposal struct {
	Goals []string // the goals that fix the flake, in the order of its tests, without duplicates
	New   string   // the goal among them that Propose created; "" when none
	Title string   // the title of New
	// Approved says that mill approved New itself (AutoApprove).
	Approved bool
	// Landed are the landed goals that fix the rest of the flake, whose fix seen.Head lacks.
	Landed []string

	// Folded are the failures added to an open flaky-fix goal instead of a new goal.
	Folded []Folded

	landed []store.FlakyName // what Landed fixes
}

// AllLanded reports whether every flake has a landed fix that the task lacks: moving the task
// onto its base brings it.
func (p Proposal) AllLanded() bool { return len(p.Landed) > 0 && len(p.Goals) == 0 }

// Propose returns the goals that fix the flaky tests of seen, and creates one draft goal for
// the tests that no open goal fixes and whose fix has not landed without seen.Head holding it
// (Proposal.Landed). A command whose tests are not known is fixed as a whole.
// The new goal is approved when AutoApprove allows it (Proposal.Approved).
// Call it after the gate-flaky event is recorded.
// For a failure on the base branch (no seen.TaskID) no task was moved onto a fix before, and
// the events of the new goal have an empty for_task.
func Propose(ctx context.Context, s *store.Store, cfg config.Config, seen Seen) (Proposal, error) {
	names := allNames(seen.Runs)
	if len(names) == 0 {
		return Proposal{}, nil
	}
	var p Proposal
	names, err := p.takeLanded(ctx, s, seen, names)
	if err != nil {
		return Proposal{}, err
	}
	if len(names) == 0 {
		return p, nil
	}
	fails := failures(seen, names)
	if names, err = p.foldInto(ctx, s, seen, names); err != nil {
		return Proposal{}, err
	}
	if len(names) == 0 {
		return p, nil
	}
	earlier := map[store.FlakyName]int{}
	for _, n := range names {
		c, err := s.CountGateFlaky(ctx, n, seen.EventSeq)
		if err != nil {
			return Proposal{}, err
		}
		earlier[n] = c
	}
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
	if created != "" {
		var where []failure
		for _, n := range names {
			if f, ok := fails[n]; ok && goals[n] == created {
				where = append(where, f)
			}
		}
		if err := draftedWhere(ctx, s, created, seen.TaskID, where); err != nil {
			return Proposal{}, err
		}
		if p.Approved, _, err = AutoApprove(ctx, s, cfg, created, seen.TaskID); err != nil {
			return Proposal{}, err
		}
	}
	for _, n := range names {
		if id := goals[n]; !slices.Contains(p.Goals, id) {
			p.Goals = append(p.Goals, id)
		}
	}
	return p, nil
}

// takeLanded records in p those of names whose fix has landed and that seen.Head lacks, and
// returns the others. A landed goal the task was told to move onto once does not count again;
// the base branch (no seen.TaskID) was never told to.
func (p *Proposal) takeLanded(ctx context.Context, s *store.Store, seen Seen, names []store.FlakyName) (rest []store.FlakyName, err error) {
	if seen.Head == "" {
		return names, nil
	}
	var evs []store.Event
	if seen.TaskID != "" {
		if evs, err = s.TaskEvents(ctx, seen.TaskID); err != nil {
			return nil, fmt.Errorf("read the events of %s to find the fixes it was moved onto: %w", seen.TaskID, err)
		}
	}
	var moved []string
	for _, e := range evs {
		if e.Kind != "gate-flaky-blocked" {
			continue
		}
		var d store.GateFlakyBlockedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return nil, fmt.Errorf("task %s: corrupt gate-flaky-blocked event %d: %w; check the mill database", seen.TaskID, e.Seq, err)
		}
		moved = append(moved, d.Landed...)
	}
	for _, n := range names {
		id, err := s.LandedFlakyFix(ctx, n)
		if err != nil {
			return nil, err
		}
		lacks := false
		if id != "" && !slices.Contains(moved, id) {
			if lacks, err = LacksFix(ctx, s, seen.Dir, id, seen.Head); err != nil {
				return nil, err
			}
		}
		if !lacks {
			rest = append(rest, n)
			continue
		}
		p.landed = append(p.landed, n)
		if !slices.Contains(p.Landed, id) {
			p.Landed = append(p.Landed, id)
		}
	}
	return rest, nil
}

// LacksFix reports whether head lacks the commit that a task of the landed goal goalID landed
// in, in the repository at dir. A commit that git does not know does not count.
func LacksFix(ctx context.Context, s *store.Store, dir, goalID, head string) (bool, error) {
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return false, fmt.Errorf("read the tasks of goal %s: %w", goalID, err)
	}
	for _, t := range tasks {
		if t.Status == store.TaskDropped {
			continue
		}
		commit, err := s.LandedCommit(ctx, t.ID)
		if err != nil {
			return false, err
		}
		if commit == "" {
			continue
		}
		if _, err := gitx.RevParse(ctx, dir, commit+"^{commit}"); err != nil {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			continue
		}
		in, err := gitx.IsAncestor(ctx, dir, commit, head)
		if err != nil {
			return false, fmt.Errorf("check whether %s holds %s, which landed in %s: %w", head, t.ID, commit, err)
		}
		if !in {
			return true, nil
		}
	}
	return false, nil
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

// seenIn names where a flake was seen in an error text: the task, or the base branch.
func seenIn(taskID string) string {
	if taskID == "" {
		return "the base branch"
	}
	return taskID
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
	var checks, stress []string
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
		if cmd, ok := stressCommand(cfg.Rerun, r.Cmd, failedCases(r, covered)); ok && !slices.Contains(checks, cmd) {
			checks = append(checks, cmd)
			stress = append(stress, cmd)
		}
	}
	t := taskspec.Spec{
		ID: TaskID, Title: title, Kind: "implement", Spec: specText(seen, names, earlier, runs, stress), Checks: checks,
		Acceptance: []string{
			"The cause of the flaky failure is found and stated in the summary.",
			"The cause is fixed; when it is a bug in the code, the fix is in the code and not in the test.",
			"The test is not skipped or retried, and the change is more than a raised time limit.",
		},
	}
	if len(stress) > 0 {
		t.Acceptance = append(t.Acceptance, "The test passes under "+quoted(stress)+".")
	}
	if len(checks) == 0 {
		t.Kind = "test" // an implement task needs a check
	}
	t.ApplyDefaults()
	return plan.Plan{Goal: title, Assumptions: []string{}, Tasks: []taskspec.Spec{t}}
}

// stressCommand builds the command that runs the failed tests of cmd under rule.Stress. ok is
// false when rule sets none or gate.NarrowCommand cannot name the tests.
func stressCommand(rule *config.RerunRule, cmd string, failed []gate.TestCase) (string, bool) {
	if rule == nil || rule.Stress == "" {
		return "", false
	}
	stress := *rule // the configured rule is shared
	stress.Cmd = rule.Stress
	return gate.NarrowCommand(&stress, cmd, failed)
}

// quoted lists cmds in backquotes.
func quoted(cmds []string) string { return "`" + strings.Join(cmds, "` and `") + "`" }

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

// specText is the spec of the task that fixes names, which failed in runs; stress are the
// commands that run its tests on an overloaded machine.
func specText(seen Seen, names []store.FlakyName, earlier map[store.FlakyName]int, runs []gate.FlakyRun, stress []string) string {
	var b strings.Builder
	if seen.TaskID == "" {
		fmt.Fprintf(&b, "The CI of the base branch failed twice on the same tests, %s.\n\nFix:\n", seen.Where)
	} else {
		fmt.Fprintf(&b, "A gate failed and passed when it was run again on the same code. Seen in task %s, %s.\n\nFix:\n", seen.TaskID, seen.Where)
	}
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
	if len(stress) > 0 {
		fmt.Fprintf(&b, "\nThe test must pass however slow the machine is. Run it on an overloaded machine with %s.\n", quoted(stress))
	}
	return b.String()
}

// BlockReason is why a task whose gate was flaky in runs is blocked until p.Goals, none when
// the fix could not be proposed, have fixed it. It leaves out what p.Landed fix.
func (p Proposal) BlockReason(runs []gate.FlakyRun) string {
	names := slices.DeleteFunc(allNames(runs), func(n store.FlakyName) bool { return slices.Contains(p.landed, n) })
	if len(p.Goals) == 0 {
		return namesLabel(names) + ": mill could not propose its fix; plan it by hand and merge it, then retry this task"
	}
	return fmt.Sprintf("%s: its fix is proposed as %s; merge it and mill retries this task when it lands", namesLabel(names), strings.Join(p.Goals, ", "))
}

// LandedReason says that what was flaky in runs is fixed on base already (AllLanded), and what
// happens next.
func (p Proposal) LandedReason(runs []gate.FlakyRun, base, next string) string {
	return fmt.Sprintf("%s is fixed on %s (%s); %s", RunsLabel(runs), base, strings.Join(p.Landed, ", "), next)
}

// RunsLabel names what is flaky in runs in a block reason or a line of text.
func RunsLabel(runs []gate.FlakyRun) string { return namesLabel(allNames(runs)) }

// allNames returns what is flaky in runs, in their order.
func allNames(runs []gate.FlakyRun) []store.FlakyName {
	var names []store.FlakyName
	for _, r := range runs {
		for _, n := range runNames(r) {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
	}
	return names
}

func namesLabel(names []store.FlakyName) string {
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
