package flakyfix

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

// logLines caps the log excerpt that is folded into a goal.
const logLines = 20

// Folded is a flaky failure that Propose added to an open flaky-fix goal instead of drafting a
// new goal for it.
type Folded struct {
	Goal string // the goal the failure was added to
	Test string // the failing test
	Why  string // what the failure has in common with the goal
}

// String is the line callers print: "added to <goal> (same cause: <why>)".
func (f Folded) String() string {
	return fmt.Sprintf("added to %s (same cause: %s)", f.Goal, f.Why)
}

// failure is where a flaky test failed, as far as its output says.
type failure struct {
	test, pkg, file, callPath, log string
}

// failures returns the failure of each test in names that seen has a failed test case for.
func failures(seen Seen, names []store.FlakyName) map[store.FlakyName]failure {
	out := map[store.FlakyName]failure{}
	for _, n := range names {
		if n.Kind != store.FlakyTest {
			continue
		}
		for _, r := range seen.Runs {
			var tc gate.TestCase
			found := false
			for _, c := range r.Failed {
				if topTest(c.Name) == n.Name {
					if !found || (tc.Output == "" && c.Output != "") {
						tc = c
					}
					found = true
				}
			}
			if !found {
				continue
			}
			output := tc.Output
			if strings.TrimSpace(output) == "" {
				output = r.Tail
			}
			f := failure{test: tc.Name, pkg: tc.Package, log: excerpt(output)}
			f.callPath, f.file = locate(output, n.Name)
			out[n] = f
			break
		}
	}
	return out
}

// excerpt is the end of output, at most logLines lines.
func excerpt(output string) string {
	lines := strings.Split(strings.TrimRight(output, "\n"), "\n")
	if len(lines) > logLines {
		lines = lines[len(lines)-logLines:]
	}
	return strings.Join(lines, "\n")
}

var (
	fileLine    = regexp.MustCompile(`^(\S+\.go):\d+`)
	testFileRef = regexp.MustCompile(`([\w.\-]+_test\.go):\d+`)
)

type frame struct{ fn, file string }

// stackFrames reads the frames of the Go stack traces in output, innermost first, without the
// runtime's, panic's and testing's.
func stackFrames(output string) []frame {
	lines := strings.Split(output, "\n")
	var out []frame
	for i := 0; i+1 < len(lines); i++ {
		fn := strings.TrimSpace(lines[i])
		m := fileLine.FindStringSubmatch(strings.TrimSpace(lines[i+1]))
		if m == nil || !strings.HasSuffix(fn, ")") || !strings.Contains(fn, "(") {
			continue
		}
		fn = fn[:strings.LastIndex(fn, "(")]
		if j := strings.LastIndex(fn, "/"); j >= 0 {
			fn = fn[j+1:]
		}
		if fn == "panic" || strings.HasPrefix(fn, "runtime.") || strings.HasPrefix(fn, "testing.") {
			continue
		}
		out = append(out, frame{fn: fn, file: path.Base(m[1])})
		i++
	}
	return out
}

// testFunc returns the test function that fn is, or is a closure of ("pkg.TestX.func1" is TestX).
func testFunc(fn string) string {
	_, rest, ok := strings.Cut(fn, ".")
	if !ok {
		return ""
	}
	top, _, _ := strings.Cut(rest, ".")
	if strings.HasPrefix(top, "Test") {
		return top
	}
	return ""
}

// locate returns the call path of the failure of test in output, and its test file. The call
// path runs from the test function down to the first frame outside the test file. A failure
// without a stack has the test as its call path.
func locate(output, test string) (callPath, file string) {
	frames := stackFrames(output)
	k := -1
	for i, f := range frames {
		if strings.HasSuffix(f.file, "_test.go") && testFunc(f.fn) != "" {
			k = i // the outermost one
		}
	}
	if k >= 0 {
		var names []string
		for i := k; i >= 0; i-- {
			names = append(names, frames[i].fn)
			if !strings.HasSuffix(frames[i].file, "_test.go") {
				break
			}
		}
		return strings.Join(names, " > "), frames[k].file
	}
	if m := testFileRef.FindStringSubmatch(output); m != nil {
		file = path.Base(m[1])
	}
	return test, file
}

// fileKey names a test file of a package.
func fileKey(pkg, file string) string {
	if file == "" {
		return ""
	}
	if pkg == "" {
		return file
	}
	return pkg + "/" + file
}

// matchGoal returns why f has the same cause as goal g, or "" when it does not: the package and
// the call path agree, or the test file is the same.
func matchGoal(g store.FlakyFixGoal, f failure) string {
	has := func(list []string, v string) bool {
		if v == "" {
			return false
		}
		for _, x := range list {
			if x == v {
				return true
			}
		}
		return false
	}
	if has(g.Packages, f.pkg) && has(g.CallPaths, f.callPath) {
		return fmt.Sprintf("package %s, call path %s", f.pkg, f.callPath)
	}
	if k := fileKey(f.pkg, f.file); has(g.TestFiles, k) {
		return "test file " + k
	}
	return ""
}

// foldInto folds the failures of names into the oldest open flaky-fix goal each matches, and
// returns the names no goal took. It does nothing when a test is already fixed by an open goal.
func (p *Proposal) foldInto(ctx context.Context, s *store.Store, seen Seen, names []store.FlakyName) ([]store.FlakyName, error) {
	fails := failures(seen, names)
	if len(fails) == 0 {
		return names, nil
	}
	open, err := s.OpenFlakyFixGoals(ctx)
	if err != nil {
		return nil, err
	}
	var rest []store.FlakyName
	for _, n := range names {
		f, ok := fails[n]
		if !ok {
			rest = append(rest, n)
			continue
		}
		covered := false
		for _, g := range open {
			covered = covered || slices.Contains(g.FlakyNames, n)
		}
		if covered {
			rest = append(rest, n) // ProposeFlakyFix returns that goal
			continue
		}
		taken := false
		for _, g := range open {
			why := matchGoal(g, f)
			if why == "" {
				continue
			}
			if err := s.FoldFlakyFailure(ctx, g.ID, store.FoldedFailure{
				Test: f.test, Package: f.pkg, TestFile: fileKey(f.pkg, f.file), CallPath: f.callPath, Log: f.log,
			}); err != nil {
				return nil, fmt.Errorf("fold the flaky failure of %s into goal %s: %w", f.test, g.ID, err)
			}
			p.Folded = append(p.Folded, Folded{Goal: g.ID, Test: f.test, Why: why})
			p.Goals = appendUnique(p.Goals, g.ID)
			taken = true
			break
		}
		if !taken {
			rest = append(rest, n)
		}
	}
	return rest, nil
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// draftedWhere records that goalID was drafted for task forTask ("" for the base branch), with
// where the failures of the tests it fixes are, so that later failures can be folded into it.
func draftedWhere(ctx context.Context, s *store.Store, goalID, forTask string, fails []failure) error {
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return fmt.Errorf("read the flaky-fix goal %s to record its plan: %w", goalID, err)
	}
	d := store.FlakyFixDraftedData{PlanSHA256: PlanSHA256(g.Plan), ForTask: forTask}
	for _, f := range fails {
		d.Packages = addNonEmpty(d.Packages, f.pkg)
		d.TestFiles = addNonEmpty(d.TestFiles, fileKey(f.pkg, f.file))
		d.CallPaths = addNonEmpty(d.CallPaths, f.callPath)
	}
	if _, err := s.AppendEvent(ctx, "flaky-fix-drafted", goalID, "", d); err != nil {
		return fmt.Errorf("record that goal %s was drafted to fix the flaky tests of %s: %w", goalID, seenIn(forTask), err)
	}
	return nil
}

func addNonEmpty(list []string, v string) []string {
	if v == "" {
		return list
	}
	return appendUnique(list, v)
}
