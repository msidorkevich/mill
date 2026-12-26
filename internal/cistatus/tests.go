package cistatus

import (
	"regexp"
	"slices"
	"strings"
)

// FailedTest is a failing test and the import path of its package.
type FailedTest struct{ Pkg, Name string }

var (
	// go test text output: a failing test, and the package line that closes its package.
	logGoFail = regexp.MustCompile(`^\s*--- FAIL: (\S+) \(`)
	logGoPkg  = regexp.MustCompile(`^(?:FAIL|ok)\s*\t(\S+)`)
	// gotestsum summary: "=== FAIL: <pkg> <Name> (dur)"; the name is empty for a package.
	logSumFail    = regexp.MustCompile(`^=== FAIL: (\S+) +(\S+) \(`)
	logSumPkgFail = regexp.MustCompile(`^=== FAIL: (\S+) +\(`)
	// A test-binary timeout and the tests it lists as running.
	logTimeout = regexp.MustCompile(`^panic: test timed out after `)
	logRunning = regexp.MustCompile(`^\s*running tests:\s*$`)
	logRunTest = regexp.MustCompile(`^\s+(\S+) \(`)
)

// FailingTests returns the failing tests named in a CI log, sorted and without duplicates. It
// understands go test text output, gotestsum summaries and the "running tests:" block of a
// test-binary timeout. named is false when the log names no failing test or a failing package
// has no named test (a build error, another panic).
func FailingTests(log string) (tests []FailedTest, named bool) {
	var pending []string // tests seen since the last package line, package not yet known
	named = true
	listed := map[string]bool{} // packages with a test named by a gotestsum line
	inTimeout, inRunning := false, false
	for _, line := range strings.Split(strings.ReplaceAll(log, "\r\n", "\n"), "\n") {
		if inRunning {
			if m := logRunTest.FindStringSubmatch(line); m != nil {
				pending = append(pending, m[1])
				continue
			}
			inRunning = false
		}
		if logTimeout.MatchString(line) {
			inTimeout = true
			continue
		}
		if inTimeout && logRunning.MatchString(line) {
			inTimeout, inRunning = false, true
			continue
		}
		if m := logSumFail.FindStringSubmatch(line); m != nil {
			tests = append(tests, FailedTest{Pkg: m[1], Name: m[2]})
			listed[m[1]] = true
			continue
		}
		if logSumPkgFail.MatchString(line) {
			named = false
			continue
		}
		if m := logGoFail.FindStringSubmatch(line); m != nil {
			pending = append(pending, m[1])
			continue
		}
		m := logGoPkg.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.HasPrefix(line, "FAIL") {
			switch {
			case len(pending) > 0:
				for _, name := range pending {
					tests = append(tests, FailedTest{Pkg: m[1], Name: name})
				}
			case !listed[m[1]]:
				named = false
			}
		}
		pending = nil
		inTimeout = false
	}
	if len(pending) > 0 || len(tests) == 0 {
		named = false
	}
	slices.SortFunc(tests, func(a, b FailedTest) int {
		if c := strings.Compare(a.Pkg, b.Pkg); c != 0 {
			return c
		}
		return strings.Compare(a.Name, b.Name)
	})
	return slices.Compact(tests), named
}
