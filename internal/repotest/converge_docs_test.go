package repotest

import (
	"fmt"
	"strings"
	"testing"
)

// convergeDocWords returns body with every run of white space as one space, so a phrase matches
// whatever line break the text has.
func convergeDocWords(body string) string {
	return strings.Join(strings.Fields(body), " ")
}

// convergeDocMissing reports each phrase of want that body lacks, and each phrase of banned it has.
func convergeDocMissing(body string, want, banned []string) []string {
	text := convergeDocWords(body)
	var problems []string
	for _, w := range want {
		if !strings.Contains(text, w) {
			problems = append(problems, fmt.Sprintf("missing %q", w))
		}
	}
	for _, b := range banned {
		if strings.Contains(text, b) {
			problems = append(problems, fmt.Sprintf("still says %q", b))
		}
	}
	return problems
}

// TestGuideDescribesRebaseBeforeGate checks that the GUIDE says the gate runs on the task moved
// onto the current tip of its base, and what a conflict that cannot be settled does.
func TestGuideDescribesRebaseBeforeGate(t *testing.T) {
	body := string(repoFile(t, "docs/GUIDE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"**Rebase before the gate.**",
		"moves the task's own commits onto the current tip of its base when that tip has moved",
		"recorded in the branch and as a `task-rebased` event",
		"The resolver runs only when the move conflicts.",
		"A conflict it cannot settle leaves the branch at its old head, does not run the gate, and fails the attempt",
		"the conflict becomes a `mill` finding for the implementer",
	}, nil) {
		t.Errorf("docs/GUIDE.md: %s", p)
	}
}

// TestGuideDescribesBlockingFindingsAndFollowUps checks that the GUIDE says only blocking findings
// fail an attempt, and where the follow-ups are listed.
func TestGuideDescribesBlockingFindingsAndFollowUps(t *testing.T) {
	body := string(repoFile(t, "docs/GUIDE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"**Blocking and follow-up findings.**",
		"The verifier marks each finding `blocking`",
		"Only blocking findings fail a verdict and an attempt",
		"records the follow-ups of a verdict in a `verifier-follow-up` event",
		"`Follow-ups (non-blocking verifier findings)`",
		"`mill goal show --json` gives them as `follow_ups`",
		"a follow-up is marked `(non-blocking)`",
		"An attempt is not counted when every blocking finding of its verdict is a verifier finding",
		"reports it with `gate_required` true and `blocking` false, which makes it a follow-up",
		"When such a finding is marked blocking instead",
	}, []string{
		"An attempt is not counted when every finding of its verdict is a verifier finding",
		"reports it with `gate_required`, and the verdict passes",
		"reports it as a blocking finding with `gate_required`",
	}) {
		t.Errorf("docs/GUIDE.md: %s", p)
	}
}

// TestGuideDescribesWaitForSentBackParent checks that a child of a parent being redone is held with
// the wait reason, not blocked, and continues by itself.
func TestGuideDescribesWaitForSentBackParent(t *testing.T) {
	body := string(repoFile(t, "docs/GUIDE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"**A child of a parent that is redone.**",
		"the wait reason `waiting for <parent> to be published again`",
		"the child stays pending and is held, with the wait reason",
		"continues by itself, with no `--retry-blocked`",
		"A pending child of a parent that was done before and is not done now records",
		"The exception is a dependency that was done before and is being redone",
		"`dependency g1/a of g1/c is blocked, so it cannot be restacked onto main; run it first, then mill run g1 --retry-blocked`",
		"A dependency that is pending or running again does not block the task",
		"the wait reason `waiting for g1/a to be published again`",
	}, []string{
		"dependency g1/a of g1/b is pending, so it cannot be restacked onto main",
	}) {
		t.Errorf("docs/GUIDE.md: %s", p)
	}
}

// TestGuideListsSelfClearingBlockAmongWaits checks that the GUIDE's list of a task's waits has the
// block that clears by itself, and names the operator only for a block the operator must clear.
func TestGuideListsSelfClearingBlockAmongWaits(t *testing.T) {
	body := string(repoFile(t, "docs/GUIDE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"a block that clears by itself: what clears it, such as `clears when g1/x lands`",
		"(`the operator: <reason>`): shown only when you must act",
	}, []string{
		"the operator: the task waits for you.",
	}) {
		t.Errorf("docs/GUIDE.md: %s", p)
	}
}

// TestGuideSaysRunPicksUpRetryAndGrant checks that the GUIDE says a running run that waits on the
// goal picks up a retry or a grant without a restart, and that no sentence says otherwise.
func TestGuideSaysRunPicksUpRetryAndGrant(t *testing.T) {
	body := string(repoFile(t, "docs/GUIDE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"The waiting run needs no restart and no `--retry-blocked`",
		"a plain blocked or failed task is back to pending",
		"keeps its status and is handed to the run as a retry request",
		"the waiting run picks the task up and runs it",
		"A running `mill run` that waits on the goal picks the granted task up, without a restart or `--retry-blocked`.",
	}, []string{
		"takes the next retry request for that goal, or a goal request",
		"reaches the run that is waiting and the retry starts in it",
		"`mill task grant <id>` records a new status",
	}) {
		t.Errorf("docs/GUIDE.md: %s", p)
	}
}

// TestReferenceDescribesFindingsEventsAndWaits checks the contracts of the REFERENCE: the wait
// reason, the events, the verifier's blocking field, the JSON fields and the wait row of a block
// that clears by itself.
func TestReferenceDescribesFindingsEventsAndWaits(t *testing.T) {
	body := string(repoFile(t, "docs/REFERENCE.md"))
	for _, p := range convergeDocMissing(body, []string{
		"`waiting for <goal/task> to be published again`",
		"a dependency of the pending task was done before and is being redone",
		"a parent or a more distant ancestor was pending or running again",
		"`verifier-follow-up` (scope `task`)",
		"`findings` (the non-blocking findings, each with `non_blocking: true`)",
		"`task-rebased` (scope `task`) is also written",
		"`old_start` and `new_start`",
		"`blocking` (a required boolean)",
		"`non_blocking: true` (omitted when false)",
		"`mill/goal@1` has `follow_ups`, never null",
		"`waiting: clears when g1/x lands`",
		"`waiting: the operator: <reason>`",
		"`waiting: its budget`",
		"A running `mill run` that waits on the goal for the operator picks the granted task up, with no restart and no `--retry-blocked`.",
		"followed by the blocking verifier findings of the most recent failed verdict (follow-ups are not sent)",
	}, []string{
		"followed by the verifier findings of the most recent failed verdict",
		"whose verifier findings are all new",
		"A pending task whose dependencies are not done records no reason: the task tree",
		"`wait_reason` is set on a ready pending task (all",
	}) {
		t.Errorf("docs/REFERENCE.md: %s", p)
	}
}

// TestProgressTicksFindingsFixedByConverge checks that findings 383, 384, 388 and 389 are ticked
// with a Done note, and that finding 370 stays open.
func TestProgressTicksFindingsFixedByConverge(t *testing.T) {
	body := string(repoFile(t, "docs/PROGRESS.md"))
	for _, p := range progressTickProblems(body, "383", "384", "388", "389") {
		t.Error(p)
	}
	if !strings.Contains(body, "- [ ] Finding 370:") {
		t.Error("docs/PROGRESS.md finding 370 is not open; it must stay unticked")
	}
}
