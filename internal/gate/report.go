package gate

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"
)

const (
	// reportMaxOutput is how many bytes of output a TestCase keeps (the end of it).
	reportMaxOutput = 8 << 10
	// reportMaxCases is how many entries the Failed and Skipped lists keep.
	reportMaxCases = 200
)

// TestCase is one failed or skipped test read from a test report.
type TestCase struct {
	Package string `json:"package,omitempty"`
	Name    string `json:"name"`
	Output  string `json:"output,omitempty"`
	// File is the report file the test was read from, as TestReport.Files names it.
	File string `json:"-"`
}

// TestReport is the structured result of the test reports in a directory.
type TestReport struct {
	Failed  []TestCase `json:"failed"`
	Skipped []TestCase `json:"skipped,omitempty"`
	// Files names the report files read: base names for MILL_TEST_REPORT_DIR, worktree-relative
	// slash paths for test_reports matches.
	Files []string `json:"files"`
}

// ReadReports reads the test reports in dir: *.json files as go test -json event streams
// and *.xml files as JUnit XML. Other files and subdirectories are ignored. A report file
// that is empty or cannot be read or parsed is skipped with a note saying why; it is never
// an error. rep is nil when no file could be read as a report, so that callers fall back to
// scraping the text output.
func ReadReports(dir string) (rep *TestReport, notes []string) {
	files, notes := reportDirFiles(dir)
	rep, more := readReportFiles(files)
	return rep, append(notes, more...)
}

// reportFile is a report file to read: Path is where it is, Name what TestReport.Files and
// notes call it.
type reportFile struct{ Path, Name string }

// reportDirFiles lists the *.json and *.xml regular files in dir, sorted by name.
func reportDirFiles(dir string) ([]reportFile, []string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, []string{fmt.Sprintf("reports directory %s: %v; ignored", dir, err)}
	}
	// os.ReadDir returns the entries sorted by file name.
	var files []reportFile
	for _, e := range entries {
		name := e.Name()
		if !e.Type().IsRegular() || reportKind(name) == "" {
			continue
		}
		files = append(files, reportFile{Path: filepath.Join(dir, name), Name: name})
	}
	return files, nil
}

// reportKind returns "json" or "xml" for a report file name, or "" for any other file.
func reportKind(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".json":
		return "json"
	case ".xml":
		return "xml"
	}
	return ""
}

// readReportFiles reads files into one TestReport and applies the caps to it. A file that is
// empty or cannot be read or parsed is skipped with a note. rep is nil when no file could be
// read as a report.
func readReportFiles(files []reportFile) (rep *TestReport, notes []string) {
	r := &TestReport{}
	for _, f := range files {
		kind := reportKind(f.Name)
		if kind == "" {
			continue
		}
		b, err := os.ReadFile(f.Path)
		if err != nil {
			notes = append(notes, fmt.Sprintf("report %s: %v; ignored", f.Name, err))
			continue
		}
		if len(strings.TrimSpace(string(b))) == 0 {
			notes = append(notes, fmt.Sprintf("report %s: empty file; ignored", f.Name))
			continue
		}
		var failed, skipped []TestCase
		if kind == "json" {
			failed, skipped, err = parseGoTestJSON(b)
		} else {
			failed, skipped, err = parseJUnit(b)
		}
		if err != nil {
			notes = append(notes, fmt.Sprintf("report %s: %v; ignored", f.Name, err))
			continue
		}
		for i := range failed {
			failed[i].File = f.Name
		}
		for i := range skipped {
			skipped[i].File = f.Name
		}
		r.Failed = append(r.Failed, failed...)
		r.Skipped = append(r.Skipped, skipped...)
		r.Files = append(r.Files, f.Name)
	}
	if len(r.Files) == 0 {
		return nil, notes
	}
	notes = append(notes, r.applyCaps()...)
	return r, notes
}

// applyCaps enforces reportMaxOutput and reportMaxCases and returns a note for each cap hit.
func (r *TestReport) applyCaps() []string {
	var notes []string
	for _, l := range []struct {
		kind  string
		cases *[]TestCase
	}{{"failed", &r.Failed}, {"skipped", &r.Skipped}} {
		if n := len(*l.cases); n > reportMaxCases {
			*l.cases = (*l.cases)[:reportMaxCases]
			notes = append(notes, fmt.Sprintf("report: %d %s tests, only the first %d kept", n, l.kind, reportMaxCases))
		}
		cut := 0
		for i := range *l.cases {
			tc := &(*l.cases)[i]
			if len(tc.Output) > reportMaxOutput {
				tc.Output = reportTail(tc.Output, reportMaxOutput)
				cut++
			}
		}
		if cut > 0 {
			notes = append(notes, fmt.Sprintf("report: output of %d %s tests cut to the last %d bytes", cut, l.kind, reportMaxOutput))
		}
	}
	return notes
}

// reportTail returns at most n bytes from the end of s, starting at a rune boundary.
func reportTail(s string, n int) string {
	i := len(s) - n
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return s[i:]
}

// key returns the GoTestFailures key of a failed test case.
func (tc TestCase) key() string {
	if tc.Name == "" {
		return goPkgKey + tc.Package
	}
	return tc.Name
}

// FailedKeys returns the keys of the failed tests, sorted and without duplicates, in the
// format of GoTestFailures: the test name, or "pkg:<package>" for a package that failed
// without a failing test of its own.
func (r *TestReport) FailedKeys() []string {
	if r == nil {
		return nil
	}
	var keys []string
	for _, tc := range r.Failed {
		keys = append(keys, tc.key())
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// Output returns the output of the failed test with the given FailedKeys key. When several
// failed tests share the key (same test name in different packages), their outputs are
// joined. ok is false when no failed test has the key.
func (r *TestReport) Output(key string) (string, bool) {
	if r == nil {
		return "", false
	}
	var outs []string
	for _, tc := range r.Failed {
		if tc.key() == key {
			outs = append(outs, tc.Output)
		}
	}
	return strings.Join(outs, "\n"), len(outs) > 0
}

// goTestEvent is one line of go test -json output (see go doc test2json).
type goTestEvent struct {
	Action      string
	Package     string
	Test        string
	Output      string
	ImportPath  string // build-output, build-fail
	FailedBuild string // set on a package's fail event when its build failed
}

// parseGoTestJSON reads a go test -json event stream.
func parseGoTestJSON(b []byte) (failed, skipped []TestCase, err error) {
	type testKey struct{ pkg, test string }
	testOut := map[testKey]*strings.Builder{}
	pkgOut := map[string]*strings.Builder{}
	buildOut := map[string]*strings.Builder{} // by ImportPath
	pkgTestFailed := map[string]bool{}
	pkgReported := map[string]bool{}
	appendTo := func(m map[string]*strings.Builder, k, s string) {
		if m[k] == nil {
			m[k] = &strings.Builder{}
		}
		m[k].WriteString(s)
	}
	text := func(sb *strings.Builder) string {
		if sb == nil {
			return ""
		}
		return sb.String()
	}
	failPkg := func(pkg, out string) {
		if pkgTestFailed[pkg] || pkgReported[pkg] {
			return
		}
		pkgReported[pkg] = true
		failed = append(failed, TestCase{Package: pkg, Output: out})
	}
	events := 0
	for i, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev goTestEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, nil, fmt.Errorf("line %d: %v", i+1, err)
		}
		if ev.Action == "" {
			return nil, nil, fmt.Errorf("line %d: no Action field, not a go test -json event", i+1)
		}
		events++
		switch {
		case ev.Action == "build-output":
			appendTo(buildOut, ev.ImportPath, ev.Output)
		case ev.Action == "build-fail":
			// A package whose build failed also gets a fail event with FailedBuild; this
			// covers streams (go vet -json, go build -json) that have no package events.
			pkg, _, _ := strings.Cut(ev.ImportPath, " ")
			failPkg(pkg, text(buildOut[ev.ImportPath]))
		case ev.Test != "":
			k := testKey{ev.Package, ev.Test}
			if testOut[k] == nil {
				testOut[k] = &strings.Builder{}
			}
			switch ev.Action {
			case "output":
				testOut[k].WriteString(ev.Output)
			case "fail":
				pkgTestFailed[ev.Package] = true
				failed = append(failed, TestCase{Package: ev.Package, Name: ev.Test, Output: testOut[k].String()})
			case "skip":
				skipped = append(skipped, TestCase{Package: ev.Package, Name: ev.Test, Output: testOut[k].String()})
			}
		case ev.Action == "output":
			appendTo(pkgOut, ev.Package, ev.Output)
		case ev.Action == "fail":
			out := text(pkgOut[ev.Package])
			if ev.FailedBuild != "" {
				out = text(buildOut[ev.FailedBuild]) + out
			}
			failPkg(ev.Package, out)
		}
	}
	if events == 0 {
		return nil, nil, errors.New("no go test -json events")
	}
	return failed, skipped, nil
}

// junitNode is a <testsuites> or <testsuite> element; suites may nest.
type junitNode struct {
	XMLName xml.Name
	Suites  []junitNode `xml:"testsuite"`
	Cases   []junitCase `xml:"testcase"`
}

type junitCase struct {
	Name      string         `xml:"name,attr"`
	Classname string         `xml:"classname,attr"`
	Failures  []junitMessage `xml:"failure"`
	Errors    []junitMessage `xml:"error"`
	Skipped   *junitMessage  `xml:"skipped"`
	SystemOut string         `xml:"system-out"`
	SystemErr string         `xml:"system-err"`
}

// name returns the test name as Class.method, with a trailing "()" removed (JUnit 5 writes
// name="addsTwoNumbers()"). A classname with a slash is a Go import path (go-junit-report,
// gotestsum), whose test names stay as they are so they match go test's own names.
func (c junitCase) name() string {
	n := strings.TrimSuffix(c.Name, "()")
	if c.Classname == "" || strings.Contains(c.Classname, "/") || n == "" {
		return n
	}
	return c.Classname + "." + n
}

type junitMessage struct {
	Message string `xml:"message,attr"`
	Text    string `xml:",chardata"`
}

// text returns the message attribute followed by the element text, leaving out the message
// when the text already starts with it (as in Gradle reports).
func (m junitMessage) text() string {
	if m.Message == "" || strings.HasPrefix(strings.TrimSpace(m.Text), m.Message) {
		return reportJoin(m.Text)
	}
	return reportJoin(m.Message, m.Text)
}

// reportJoin joins the non-empty parts, one per line.
func reportJoin(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimRight(p, "\n"); strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

// parseJUnit reads a JUnit XML report with a <testsuites> or a <testsuite> root.
func parseJUnit(b []byte) (failed, skipped []TestCase, err error) {
	var root junitNode
	if err := xml.Unmarshal(b, &root); err != nil {
		return nil, nil, err
	}
	if n := root.XMLName.Local; n != "testsuites" && n != "testsuite" {
		return nil, nil, fmt.Errorf("root element <%s> is not <testsuites> or <testsuite>", n)
	}
	var walk func(n junitNode)
	walk = func(n junitNode) {
		for _, c := range n.Cases {
			if bad := append(slices.Clone(c.Failures), c.Errors...); len(bad) > 0 {
				var parts []string
				for _, m := range bad {
					parts = append(parts, m.text())
				}
				parts = append(parts, c.SystemOut, c.SystemErr)
				failed = append(failed, TestCase{Package: c.Classname, Name: c.name(), Output: reportJoin(parts...)})
			} else if c.Skipped != nil {
				skipped = append(skipped, TestCase{Package: c.Classname, Name: c.name(), Output: c.Skipped.text()})
			}
		}
		for _, s := range n.Suites {
			walk(s)
		}
	}
	walk(root)
	return failed, skipped, nil
}
