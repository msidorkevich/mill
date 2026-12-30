package plan

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/taskspec"
)

// testFuncName matches a Go test function name: Test followed by an upper-case letter or digit.
var testFuncName = regexp.MustCompile(`\bTest[A-Z0-9]\w*`)

// BrokenTestOwnerWarnings warns about every task whose spec or acceptance names a test that
// only another task owns: the change and the update of the test it breaks belong in one task.
// It is part of WarningsFor.
func (p Plan) BrokenTestOwnerWarnings() []string {
	return texts(p.BrokenTestOwnerWarningValues())
}

// BrokenTestOwnerWarningValues is BrokenTestOwnerWarnings as values. Tasks holds the naming
// task, then the task that owns the test. Each pair is reported once, in plan order.
func (p Plan) BrokenTestOwnerWarningValues() []Warning {
	var out []Warning
	for _, t := range p.Tasks {
		words := taskTexts(t)
		for _, u := range p.Tasks {
			if u.ID == t.ID {
				continue
			}
			what := brokenTestOwned(t, u, words)
			if what == "" {
				continue
			}
			out = append(out, Warning{Kind: BrokenTestOwner, Tasks: []string{t.ID, u.ID},
				Text: fmt.Sprintf("task %q changes behaviour that %s asserts, but task %q owns that test: keep the change and the update of the test it breaks in one task",
					t.ID, what, u.ID)})
		}
	}
	return out
}

// taskTexts returns the spec and the acceptance items of t.
func taskTexts(t taskspec.Spec) []string {
	return append([]string{t.Spec}, t.Acceptance...)
}

// brokenTestOwned returns the test file or test name that t names (words are t's texts) and
// u owns without t owning it, or "" when there is none. A test name counts only when both tasks
// name it, t owns non-test code in the package of a test glob of u, and t owns no test there:
// a test that t only names as evidence is not changed by t.
func brokenTestOwned(t, u taskspec.Spec, words []string) string {
	for _, w := range words {
		for _, f := range criterionPaths(w) {
			if strings.HasSuffix(f, "_test.go") && ownsMatch(u.Owns, f) && !ownsMatch(t.Owns, f) {
				return f
			}
		}
	}
	var globs []string
	for _, o := range u.Owns {
		if strings.HasSuffix(o, "_test.go") {
			globs = append(globs, o)
		}
	}
	if len(globs) == 0 {
		return ""
	}
	uNames := map[string]bool{}
	for _, w := range taskTexts(u) {
		for _, n := range testFuncName.FindAllString(w, -1) {
			uNames[n] = true
		}
	}
	for _, w := range words {
		for _, n := range testFuncName.FindAllString(w, -1) {
			if uNames[n] && ownsCodeInPackages(t.Owns, globs) && !ownsTestInPackages(t.Owns, globs) {
				return n
			}
		}
	}
	return ""
}

// ownsMatch reports whether some owns pattern matches file.
func ownsMatch(owns []string, file string) bool {
	return slices.ContainsFunc(owns, func(o string) bool { return MatchOwns(o, file) })
}

// ownsCodeInPackages reports whether owns has a non-test glob in the package of one of globs.
func ownsCodeInPackages(owns, globs []string) bool {
	for _, o := range owns {
		if strings.HasSuffix(o, "_test.go") {
			continue
		}
		for _, g := range globs {
			if GlobsOverlap(path.Dir(o), path.Dir(g)) {
				return true
			}
		}
	}
	return false
}

// ownsTestInPackages reports whether owns has a *_test.go glob in the package of one of globs.
func ownsTestInPackages(owns, globs []string) bool {
	for _, o := range owns {
		if !strings.HasSuffix(o, "_test.go") {
			continue
		}
		for _, g := range globs {
			if GlobsOverlap(path.Dir(o), path.Dir(g)) {
				return true
			}
		}
	}
	return false
}
