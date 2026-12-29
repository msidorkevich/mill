package cistatus

import "github.com/msidorkevich/mill/internal/testlog"

// FailedTest is a failing test and the import path of its package.
type FailedTest struct{ Pkg, Name string }

// FailingTests returns the failing tests named in a CI log, sorted and without duplicates.
// It calls testlog.FailingTests, the parser flakyfix shares; see it for the forms understood.
func FailingTests(log string) (tests []FailedTest, named bool) {
	found, named := testlog.FailingTests(log)
	for _, t := range found {
		tests = append(tests, FailedTest(t))
	}
	return tests, named
}
