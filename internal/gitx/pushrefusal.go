package gitx

import (
	"context"
	"errors"
	"regexp"
	"strings"
)

// permanentPushMarkers are refusals a retry cannot fix. They win over transient markers.
var permanentPushMarkers = []string{
	"protected branch hook declined",
	"protected branch",
	"gh006",
	"workflow` scope",
	"workflow scope",
	"refusing to allow",
	"non-fast-forward",
	"fetch first",
	"stale info",
	"permission denied",
	"returned error: 403",
	"http 403",
	"error: 403",
}

// transientPushMarkers are refusals the forge caused and a retry can fix.
var transientPushMarkers = []string{
	"fatal error in",
	"internal server error",
	"try again",
	"timeout",
	"timed out",
	"unavailable",
	"connection reset",
	"early eof",
	"unexpected disconnect",
	"rpc failed",
}

var http5xx = regexp.MustCompile(`(returned error|http|error): 5\d\d\b|\bhttp/[0-9.]+ 5\d\d\b|\bhttp 5\d\d\b`)

// PushRetryable reports whether a failed git push was refused for a reason the forge caused and a
// retry can fix. It is false for nil, context cancellation or expiry, and any refusal a retry
// cannot fix (protected branch, workflow permission, non-fast-forward, stale lease, 403). A text
// with both a permanent and a transient marker is not retryable. Unknown text is not retryable.
func PushRetryable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	text := strings.ToLower(err.Error())
	for _, m := range permanentPushMarkers {
		if strings.Contains(text, m) {
			return false
		}
	}
	for _, m := range transientPushMarkers {
		if strings.Contains(text, m) {
			return true
		}
	}
	return http5xx.MatchString(text)
}
