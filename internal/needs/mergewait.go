package needs

import "fmt"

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
	TaskStatus   string // task status; "ci-green" is required
	Mergeable    string // forge mergeability: "mergeable", "conflicting" or anything else (unknown)
	CIFixActive  bool   // a CI fix is queued or running
	Unlanded     []UnlandedDep
}

// MergeWait returns "" when merging the PR is safe, otherwise one "waiting: ..." text for the
// first unmet rule: parent, CI fixer, CI not final or at an older head, CI failed, draft,
// forge mergeability. A PR that is not open or targets another branch than the base is never "".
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
	if f.CIFixActive {
		return "waiting: CI fixer"
	}
	if f.CIState == "failure" && f.CISha == f.PublishedSha {
		return "waiting: CI failed at " + shortSha(f.PublishedSha) + "; the keeper's CI fixer takes it"
	}
	if f.CIState != "success" || f.CISha != f.PublishedSha || f.PublishedSha == "" || f.TaskStatus != "ci-green" {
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

func shortSha(s string) string {
	if len(s) > 8 {
		return s[:8]
	}
	return s
}
