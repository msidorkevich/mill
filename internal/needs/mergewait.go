package needs

import (
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// UnlandedDep is a dependency of a task whose PR has not landed: the task id and the PR label
// ("#12", empty when it has no PR).
type UnlandedDep struct {
	Task    string
	PRLabel string
}

// MergeFacts are the facts MergeWait decides on.
type MergeFacts struct {
	Open         bool   // the PR is open on the forge
	TargetBranch string // branch the PR targets
	BaseBranch   string // branch it must target
	DraftKnown   bool   // the forge reported the draft state
	Draft        bool   // the PR is a draft (meaningful only with DraftKnown)
	CIState      string // recorded CI state: "success", "failure" or not final
	CISha        string // the sha CIState was recorded at
	PublishedSha string // the sha last published for the task
	TaskStatus   string // task status; "ci-green" or "mergeable" is required
	Mergeable    string // forge mergeability: "mergeable", "conflicting" or anything else (unknown)
	CIFixActive  bool   // a CI fix is queued or running
	Unlanded     []UnlandedDep
	// RedSHA is the head whose CI failed: the published head, or the head the latest final
	// failure was recorded at; "" when the head has no red record. RedChecks name its failed
	// checks.
	RedSHA    string
	RedChecks []string
	// StaleBaseRerun says a ci-stale-base event names RedSHA and the task was re-published
	// since, so CI runs on the new base; StaleTarget is that event's target sha.
	StaleBaseRerun bool
	StaleTarget    string
	// CIFixFailed is the outcome of the latest failed CI fix of the task when it is newer than
	// the red record; "" when there is none.
	CIFixFailed string
	// RerunReason is the reason (store.CIRerunReasonUnreachable or CIRerunReasonKnownFlaky) of
	// a ci-rerun event for RedSHA that no newer CI result follows: the red CI is being re-run.
	RerunReason string
}

// MergeWait returns "" when merging the PR is safe, otherwise one "waiting: ..." text for the
// first unmet rule: parent, CI red (with what the CI fixer or a re-test on the new base does
// about it), CI fixer, CI not final or at an older head, draft, forge mergeability. A PR that
// is not open or targets another branch than the base is never "".
func MergeWait(f MergeFacts) string {
	if !f.Open {
		return "waiting: PR is not open"
	}
	if f.TargetBranch != f.BaseBranch {
		return fmt.Sprintf("waiting: PR targets %s, not %s", f.TargetBranch, f.BaseBranch)
	}
	if len(f.Unlanded) > 0 {
		d := f.Unlanded[0]
		if d.PRLabel != "" {
			return fmt.Sprintf("waiting: parent %s (%s) to land", d.Task, d.PRLabel)
		}
		return fmt.Sprintf("waiting: parent %s to land", d.Task)
	}
	if f.RedSHA == "" && f.CIState == "failure" && f.CISha == f.PublishedSha && f.PublishedSha != "" {
		f.RedSHA = f.PublishedSha
	}
	if f.RedSHA != "" && f.RedSHA == f.PublishedSha {
		switch f.RerunReason {
		case store.CIRerunReasonUnreachable:
			return "CI red on " + checkList(f.RedChecks) + ", not reachable from this change: re-running CI"
		case store.CIRerunReasonKnownFlaky:
			return "CI red on " + checkList(f.RedChecks) + ", known flaky: re-running CI"
		}
	}
	if f.RedSHA != "" {
		red := "waiting: CI red at " + shortSha(f.RedSHA) + ": " + checkList(f.RedChecks)
		switch {
		case f.CIFixActive:
			return red + "; CI fix running for " + checkList(f.RedChecks)
		case f.CIFixFailed != "":
			return red + "; CI fix failed: " + f.CIFixFailed
		case f.StaleBaseRerun:
			return red + "; re-testing on the new " + f.BaseBranch + " (" + shortSha(f.StaleTarget) + ") at " + shortSha(f.PublishedSha)
		}
		return red + "; the keeper's CI fixer takes it"
	}
	if f.CIFixActive {
		return "waiting: CI fixer"
	}
	if f.CIState != "success" || f.CISha != f.PublishedSha || f.PublishedSha == "" || (f.TaskStatus != store.TaskCIGreen && f.TaskStatus != store.TaskMergeable) {
		return "waiting: CI running at " + shortSha(f.PublishedSha)
	}
	if !f.DraftKnown {
		return "waiting: draft state unknown"
	}
	if f.Draft {
		return "waiting: still a draft"
	}
	switch f.Mergeable {
	case "mergeable":
		return ""
	case "conflicting":
		return "waiting: forge reports conflicting"
	}
	return "waiting: forge has not reported mergeable"
}

// checkList names the failed checks: at most three joined by ", ", then "+N more"; "checks"
// when none is named.
func checkList(names []string) string {
	if len(names) == 0 {
		return "checks"
	}
	if len(names) <= 3 {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(names[:3], ", "), len(names)-3)
}

func shortSha(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
