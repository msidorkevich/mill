package hook

import (
	"regexp"
	"strings"
)

var prURLRe = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// PRURL is the last http(s) URL in tail with trailing ".,;:" trimmed; "" when tail has none.
func PRURL(tail string) string {
	all := prURLRe.FindAllString(tail, -1)
	for i := len(all) - 1; i >= 0; i-- {
		if u := strings.TrimRight(all[i], ".,;:"); u != "" {
			return u
		}
	}
	return ""
}
