package publish

import (
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/strx"
)

// WorkflowPermissionError is a push the forge refused because the token may not create or
// update workflow files. It is not a base-moved refusal and retrying the push cannot help: the
// token or the base branch must change first. Its text is the task's block reason.
type WorkflowPermissionError struct {
	TaskID string
	Ref    string   // the review branch that was pushed
	Remote string   // the remote it was pushed to
	SHA    string   // the commit that was refused
	Base   string   // the base branch
	Paths  []string // the workflow files the forge named
}

func (e *WorkflowPermissionError) Error() string {
	paths := strings.Join(e.Paths, ", ")
	retry := "mill task retry " + e.TaskID
	return fmt.Sprintf("the forge token cannot push workflow files (%s): it lacks the Workflows permission; the push of %s to %s was refused. "+
		"Way 1: grant the token Workflows: Read and write on the repository, then run `%s`. "+
		"Way 2: apply the change to %s yourself with `git fetch %s && git switch %s && git cherry-pick %s && git push %s %s`, then run `%s`, which lands the task as empty once the change is on %s",
		paths, e.Ref, e.Remote, retry,
		e.Base, e.Remote, e.Base, strx.Short(e.SHA), e.Remote, e.Base, retry, e.Base)
}
