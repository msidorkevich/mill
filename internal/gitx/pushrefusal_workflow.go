package gitx

import (
	"regexp"
	"slices"
	"strings"
)

// workflowRefusalMarker is the stable start of GitHub's refusal of a push that creates or updates
// a workflow file with a credential that may not. It is one of permanentPushMarkers, so
// PushRetryable reports a workflow-permission refusal as not retryable.
const workflowRefusalMarker = "refusing to allow"

// workflowRefusal matches the stable part of GitHub's refusal: "refusing to allow a Personal
// Access Token to create or update workflow `<path>` without `workflow` scope" (OAuth App and
// GitHub App variants differ only in the credential and the permission). The path follows
// "workflow ", usually in backticks.
var workflowRefusal = regexp.MustCompile("(?i)" + regexp.QuoteMeta(workflowRefusalMarker) + " .*? to create or update workflow\\s+`?([^`\\s]+)`?")

func init() {
	// The workflow-permission refusal is a permanent kind of push refusal: keep the two
	// classifications from drifting apart.
	if !slices.Contains(permanentPushMarkers, workflowRefusalMarker) {
		permanentPushMarkers = append(permanentPushMarkers, workflowRefusalMarker)
	}
}

// WorkflowPermissionRefusal reports whether err is a push the forge refused because the
// credential may not create or update workflow files, and returns the workflow paths named in
// the message. This kind of refusal is not retryable (PushRetryable reports false): the
// credential must change. Any other error, including a lease failure, is not this kind (ok=false).
func WorkflowPermissionRefusal(err error) (paths []string, ok bool) {
	if err == nil {
		return nil, false
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(err.Error(), "\n") {
		if m := workflowRefusal.FindStringSubmatch(line); m != nil && !seen[m[1]] {
			seen[m[1]] = true
			paths = append(paths, m[1])
		}
	}
	return paths, len(paths) > 0
}
