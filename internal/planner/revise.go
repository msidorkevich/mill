package planner

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Revision outcomes reported in Result.Revision.
const (
	// RevisionNone means the plan had no warnings that trigger a revision and was not revised.
	RevisionNone = ""
	// RevisionKept means the plan was revised and the revised plan was kept.
	RevisionKept = "kept"
	// RevisionRejected means the revision was invalid or failed and the first plan was kept.
	RevisionRejected = "rejected"
)

// revisePrompt returns the instructions that send a plan with warnings (broad task checks,
// parallel tasks sharing a test package, too-big tasks, a deep dependency chain) back to the planner once: the planner prompt for
// goal, the first plan raw and its warnings, with the request to fix only those. Tests of a
// shared package go into one test task or to tasks owning different packages, never chained
// with depends_on. A deep chain is shortened by merging tasks that own the same files, or by
// giving each its own files, and by dropping dependencies a task does not need for code.
func revisePrompt(goal, survey string, raw json.RawMessage, warnings []string, narrowCheck string) string {
	var b strings.Builder
	b.WriteString(PromptFor(goal, survey, nil, Toolchain{NarrowCheck: narrowCheck}))
	b.WriteString("\n# Warnings about your plan\n")
	b.WriteString("Your plan is below. It has these problems:\n")
	for _, w := range warnings {
		fmt.Fprintf(&b, "- %s\n", w)
	}
	b.WriteString("\nFix only those problems: narrow a broad check so that it runs only its own task's tests, and\n")
	b.WriteString("put the tests of one package or module in one test task, or give them to tasks that own different\n")
	b.WriteString("packages, instead of two parallel tasks sharing a test package (do not use depends_on to chain them), and split each task flagged\n")
	b.WriteString("as too big into smaller tasks of one concern each (S where possible, complexity high only on S tasks,\n")
	b.WriteString("at most 6 acceptance items), give the new tasks unique ids, and update depends_on, owns and checks to match.\n")
	b.WriteString("Shorten a deep chain: tasks that would own the same files can only run one after another, so merge them into one task,\n")
	b.WriteString("or give each task its own files (one file per part, with a small first task that defines the shared types so the rest run in parallel on it);\n")
	b.WriteString("and remove every dependency a task does not need for code.\n")
	b.WriteString("Change nothing else in the plan, and return the whole plan as JSON matching the schema.\n\n## Your plan\n")
	b.WriteString(strings.TrimSpace(string(raw)))
	b.WriteString("\n")
	return b.String()
}
