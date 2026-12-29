// Package findingrepeat decides whether verifier findings repeat earlier ones.
//
// A finding of cur repeats an earlier finding when both come from the verifier
// (Source "verifier"; gate, mill, ci and operator findings are ignored on both
// sides) and
//
//	(a) both have the same File after filepath.Clean, or both have no file, and
//	(b) their Issue texts are similar.
//
// Issue texts are compared as word sets: the text is lowercased, split into
// words of letters and digits, and words shorter than 3 characters are dropped.
// The texts are similar when the Jaccard index of the two sets (size of the
// intersection divided by size of the union) is at least Similarity (0.5).
// Two empty word sets count as similar.
package findingrepeat

import (
	"path/filepath"
	"strings"
	"unicode"

	"github.com/msidorkevich/mill/internal/prompt"
)

// Similarity is the least Jaccard index at which two Issue texts are similar.
const Similarity = 0.5

const verifier = "verifier"

// Repeats returns the verifier findings of cur that repeat an earlier verifier
// finding, in the order of cur.
func Repeats(cur, earlier []prompt.Finding) []prompt.Finding {
	type seen struct {
		file  string
		words map[string]bool
	}
	var prev []seen
	for _, e := range earlier {
		if e.Source == verifier {
			prev = append(prev, seen{cleanFile(e.File), words(e.Issue)})
		}
	}
	var out []prompt.Finding
	for _, c := range cur {
		if c.Source != verifier {
			continue
		}
		file, w := cleanFile(c.File), words(c.Issue)
		for _, p := range prev {
			if p.file == file && jaccard(w, p.words) >= Similarity {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func cleanFile(f string) string {
	if f == "" {
		return ""
	}
	return filepath.Clean(f)
}

func words(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len([]rune(w)) >= 3 {
			set[w] = true
		}
	}
	return set
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 && len(b) == 0 {
		return 1
	}
	inter := 0
	for w := range a {
		if b[w] {
			inter++
		}
	}
	return float64(inter) / float64(len(a)+len(b)-inter)
}
