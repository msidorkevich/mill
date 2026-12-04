package planner

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Revision outcomes reported in Result.Revision.
const (
	// RevisionNone means the plan had no broad task checks and was not revised.
	RevisionNone = ""
	// RevisionKept means the plan was revised and the revised plan was kept.
	RevisionKept = "kept"
	// RevisionRejected means the revision was invalid or failed and the first plan was kept.
	RevisionRejected = "rejected"
)

// revisePrompt returns the instructions that send a plan with broad task checks back to the
// planner once: the planner prompt for goal, the first plan raw and its broad-check warnings,
// with the request to narrow only those checks.
func revisePrompt(goal, survey string, raw json.RawMessage, warnings []string, narrowCheck string) string {
	var b strings.Builder
	b.WriteString(PromptFor(goal, survey, nil, Toolchain{NarrowCheck: narrowCheck}))
	b.WriteString("\n# Broad task checks in your plan\n")
	b.WriteString("Your plan is below. Some of its task checks are broad test runs that the gate already covers:\n")
	for _, w := range warnings {
		fmt.Fprintf(&b, "- %s\n", w)
	}
	b.WriteString("\nNarrow only those checks so that each runs only its own task's tests. Change nothing else in\n")
	b.WriteString("the plan, and return the whole plan as JSON matching the schema.\n\n## Your plan\n")
	b.WriteString(strings.TrimSpace(string(raw)))
	b.WriteString("\n")
	return b.String()
}
