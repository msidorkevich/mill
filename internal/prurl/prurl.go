// Package prurl finds the pull request URL in a hook's output. It is a leaf package so the
// store (which records the URL with the hook run) and the hook runner share one parser.
package prurl

import (
	"regexp"
	"strings"
)

var urlRe = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// Parse is the last http(s) URL in tail with trailing ".,;:" trimmed; "" when tail has none.
func Parse(tail string) string {
	all := urlRe.FindAllString(tail, -1)
	for i := len(all) - 1; i >= 0; i-- {
		if u := strings.TrimRight(all[i], ".,;:"); u != "" {
			return u
		}
	}
	return ""
}
