// Package prurl finds the pull request URL in a hook's output and reads the PR number from
// such a URL. It is a leaf package so the store (which records the URL with the hook run) and
// the hook runner share one parser.
package prurl

import (
	"net/url"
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

// Number is the PR number of the PR URL rawURL: the last element of its path when that is
// all ASCII digits, ignoring a query string and a fragment; "" otherwise, including when
// rawURL cannot be parsed.
func Number(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	last := u.Path[strings.LastIndex(u.Path, "/")+1:]
	if strings.Trim(last, "0123456789") != "" {
		return ""
	}
	return last
}
