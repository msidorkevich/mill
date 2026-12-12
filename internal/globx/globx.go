// Package globx matches slash-separated paths against glob patterns with `**`.
package globx

import (
	"path"
	"strings"
)

// Match reports whether the slash-separated path p matches pattern. In a pattern, `*`, `?`
// and character classes match within one path segment (as in path.Match) and a segment that
// is exactly `**` matches zero or more segments. A malformed segment matches nothing.
func Match(pattern, p string) bool {
	return matchSegs(strings.Split(pattern, "/"), strings.Split(p, "/"))
}

func matchSegs(ps, xs []string) bool {
	for len(ps) > 0 {
		if ps[0] == "**" {
			// Collapse repeated ** and try every number of skipped segments.
			for len(ps) > 0 && ps[0] == "**" {
				ps = ps[1:]
			}
			if len(ps) == 0 {
				return true
			}
			for i := 0; i <= len(xs); i++ {
				if matchSegs(ps, xs[i:]) {
					return true
				}
			}
			return false
		}
		if len(xs) == 0 {
			return false
		}
		if ok, err := path.Match(ps[0], xs[0]); err != nil || !ok {
			return false
		}
		ps, xs = ps[1:], xs[1:]
	}
	return len(xs) == 0
}

// Overlap reports whether some path could match both patterns. It may over-report when both
// patterns have a wildcard in the same segment, but never under-reports.
func Overlap(x, y string) bool {
	return overlap(strings.Split(x, "/"), strings.Split(y, "/"))
}

func overlap(xs, ys []string) bool {
	if len(xs) == 0 && len(ys) == 0 {
		return true
	}
	if len(xs) > 0 && xs[0] == "**" {
		return overlap(xs[1:], ys) || (len(ys) > 0 && overlap(xs, ys[1:]))
	}
	if len(ys) > 0 && ys[0] == "**" {
		return overlap(ys, xs)
	}
	if len(xs) == 0 || len(ys) == 0 {
		return false
	}
	return segOverlap(xs[0], ys[0]) && overlap(xs[1:], ys[1:])
}

// HasWildcard reports whether s holds a glob metacharacter (`*`, `?`, `[` or `\`).
func HasWildcard(s string) bool { return strings.ContainsAny(s, `*?[\`) }

func segOverlap(a, b string) bool {
	switch {
	case HasWildcard(a) && HasWildcard(b):
		return true
	case HasWildcard(a):
		ok, err := path.Match(a, b)
		return ok || err != nil
	case HasWildcard(b):
		ok, err := path.Match(b, a)
		return ok || err != nil
	}
	return a == b
}
