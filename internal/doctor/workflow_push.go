package doctor

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
)

// checkWorkflowPush reports whether the forge token can push workflow files, which a task
// changing files under .github/workflows/ needs. It applies only when the repository at root
// tracks such files: otherwise it returns no check. mode is forge_workflow_push: "yes" passes,
// "no" warns that such tasks are blocked at publish, and anything else ("unknown") warns that
// the token may not push them. When git cannot list the tracked files the check fails. When
// the config is not valid (cfgOK false) it is skipped, since mode is then unknown.
func checkWorkflowPush(ctx context.Context, root, configPath, mode string, cfgOK bool) []Check {
	out, err := gitx.Run(ctx, root, "ls-files", "--", ".github/workflows/")
	if err != nil {
		return []Check{{Name: "workflow_push", Status: Fail,
			Detail: fmt.Sprintf("could not list the tracked files under .github/workflows/: %v; check that git ls-files runs in %s", err, root)}}
	}
	if strings.TrimSpace(out) == "" {
		return nil
	}
	if !cfgOK {
		return []Check{{Name: "workflow_push", Status: Skip, Detail: "needs a valid config"}}
	}
	switch mode {
	case "yes":
		return []Check{{Name: "workflow_push", Status: OK,
			Detail: "forge_workflow_push = \"yes\": the forge token can push workflow files"}}
	case "no":
		return []Check{{Name: "workflow_push", Status: Warn,
			Detail: "forge_workflow_push = \"no\": tasks that change files under .github/workflows/ are blocked at publish and must be pushed by hand"}}
	default:
		return []Check{{Name: "workflow_push", Status: Warn,
			Detail: fmt.Sprintf("the forge token may not push workflow files, so a task that changes them is blocked at publish: grant the token the Workflows permission, then set forge_workflow_push = \"yes\" in %s", configPath)}}
	}
}
