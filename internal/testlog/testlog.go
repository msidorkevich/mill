// Package testlog parses the failing tests out of go test and gotestsum output.
package testlog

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
	// gotestsum package lines: "✖  <pkg> (dur)" fails like "FAIL\t<pkg>"; "✓  <pkg>" passes.
	logSumPkgX  = regexp.MustCompile(`^✖ +(\S+)`)
	logSumPkgOK = regexp.MustCompile(`^✓ +\S+`)
	// GitHub Actions line prefix (RFC 3339 timestamp) and ANSI colour escapes.
	logTimestamp = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}) `)
	logSGR       = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	// gotestsum summary: "=== FAIL: <pkg> <Name> (dur)"; the name is empty for a package.
	logSumFail    = regexp.MustCompile(`^=== FAIL: (\S+) +(\S+) \(`)
	logSumPkgFail = regexp.MustCompile(`^=== FAIL: (\S+) +\(`)
	// A test-binary timeout and the tests it lists as running.
	logTimeout = regexp.MustCompile(`^panic: test timed out after `)
	logRunning = regexp.MustCompile(`^\s*running tests:\s*$`)
	logRunTest = regexp.MustCompile(`^\s+(\S+) \(`)
)

// FailingTests returns the failing tests named in a CI log or a gate log, sorted and without duplicates. It
// understands go test text output, gotestsum summaries and the "running tests:" block of a
// test-binary timeout. Lines may carry a leading RFC 3339 timestamp and ANSI colour escapes (a
// GitHub Actions log); both are removed first. A gotestsum "✖  <pkg>" line closes a failing
// package like "FAIL\t<pkg>". named is false when the log names no failing test or a failing package
// has no named test (a build error, another panic). A package-level
// gotestsum "=== FAIL: <pkg>" line is named when the log names a failing test of that package.
func FailingTests(log string) (tests []FailedTest, named bool) {
	var pending []string // tests seen since the last package line, package not yet known
	named = true
	listed := map[string]bool{} // packages with a test named by a gotestsum line
	summed := map[string]bool{} // test names resolved by a gotestsum summary line
	var bare []string           // failed packages that had no pending name when closed
	var pkgFailed []string      // packages of "=== FAIL: <pkg>" lines without a test
	inTimeout, inRunning := false, false
	for _, line := range strings.Split(strings.ReplaceAll(log, "\r\n", "\n"), "\n") {
		line = logSGR.ReplaceAllString(logTimestamp.ReplaceAllString(line, ""), "")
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
			summed[m[2]] = true
			pending = slices.DeleteFunc(pending, func(n string) bool { return n == m[2] })
			continue
		}
		if m := logSumPkgFail.FindStringSubmatch(line); m != nil {
			pkgFailed = append(pkgFailed, m[1])
			continue
		}
		if m := logGoFail.FindStringSubmatch(line); m != nil {
			if !summed[m[1]] {
				pending = append(pending, m[1])
			}
			continue
		}
		if logSumPkgOK.MatchString(line) {
			continue
		}
		m := logGoPkg.FindStringSubmatch(line)
		failed := strings.HasPrefix(line, "FAIL")
		if m == nil {
			if m = logSumPkgX.FindStringSubmatch(line); m == nil {
				continue
			}
			failed = true
		}
		if failed {
			for _, name := range pending {
				listed[m[1]] = true
				tests = append(tests, FailedTest{Pkg: m[1], Name: name})
			}
			if len(pending) == 0 {
				bare = append(bare, m[1])
			}
		}
		pending = nil
		inTimeout = false
	}
	for _, pkg := range pkgFailed {
		if !listed[pkg] {
			named = false
		}
	}
	for _, pkg := range bare {
		if !listed[pkg] {
			named = false
		}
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
