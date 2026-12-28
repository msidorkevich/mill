package plan

import (
	"fmt"
	"slices"
)

// workflowDir is the glob of every path under the forge's workflow directory.
const workflowDir = ".github/workflows/**"

// WorkflowOwnerWarnings warns about every task whose owns can match a path under
// .github/workflows/ unless tc.WorkflowPush is "yes". It is part of WarningsFor.
func (p Plan) WorkflowOwnerWarnings(tc Toolchain) []string {
	return texts(p.WorkflowOwnerWarningValues(tc))
}

// WorkflowOwnerWarningValues is WorkflowOwnerWarnings as values, in plan order.
func (p Plan) WorkflowOwnerWarningValues(tc Toolchain) []Warning {
	if tc.WorkflowPush == "yes" {
		return nil
	}
	var out []Warning
	for _, t := range p.Tasks {
		if !slices.ContainsFunc(t.Owns, func(o string) bool { return GlobsOverlap(o, workflowDir) }) {
			continue
		}
		text := fmt.Sprintf("task %q owns workflow files (.github/workflows/) and the forge token may not push workflow files: the task will be blocked when it publishes unless the token has the Workflows permission; once it has, set forge_workflow_push = \"yes\" in .mill/config.toml",
			t.ID)
		if tc.WorkflowPush == "no" {
			text = fmt.Sprintf("task %q owns workflow files (.github/workflows/) but the forge token cannot push them: the push will be refused and the change must be pushed by hand",
				t.ID)
		}
		out = append(out, Warning{Kind: WorkflowOwner, Tasks: []string{t.ID}, Text: text})
	}
	return out
}
