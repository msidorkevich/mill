package hook

import (
	"regexp"
	"strconv"

	"github.com/msidorkevich/mill/internal/prurl"
)

// prNumberRe matches the PR number in a GitHub (/pull/N) or Bitbucket (/pull-requests/N,
// /pullrequests/N) PR URL.
var prNumberRe = regexp.MustCompile(`/(?:pull|pull-requests|pullrequests)/(\d+)(?:[/?#]|$)`)

// PRURL is the last http(s) URL in tail with trailing ".,;:" trimmed; "" when tail has none.
func PRURL(tail string) string { return prurl.Parse(tail) }

// PRNumber is the PR number in a GitHub or Bitbucket PR URL; 0 when the URL has none.
func PRNumber(url string) int {
	m := prNumberRe.FindStringSubmatch(url)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}
