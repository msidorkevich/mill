// Package strx holds small string helpers shared across mill: one-line summaries, short
// commit SHAs and command lists without blanks.
package strx

import (
	"strings"
	"unicode/utf8"
)

// OneLine collapses every run of whitespace in s, newlines included, to one space and trims
// both ends.
func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// OneLineMax is OneLine cut to at most n bytes: a longer line is cut at a character boundary
// and ends in "...". n must leave room for the "...".
func OneLineMax(s string, n int) string {
	s = OneLine(s)
	if len(s) > n {
		cut := n - len("...")
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "..."
	}
	return s
}

// Short abbreviates a commit SHA to 8 characters.
func Short(sha string) string {
	return ShortN(sha, 8)
}

// ShortN abbreviates a commit SHA to n characters; a shorter sha is returned as is.
func ShortN(sha string, n int) string {
	if len(sha) > n {
		return sha[:n]
	}
	return sha
}

// NonEmpty returns cmds without the blank ones.
func NonEmpty(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		if strings.TrimSpace(c) != "" {
			out = append(out, c)
		}
	}
	return out
}
