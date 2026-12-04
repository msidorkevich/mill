// Package skiptest finds the test skips (t.Skip, t.Skipf, t.SkipNow) a change adds, so a
// task that silences a test instead of fixing it is on record.
package skiptest

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
)

// Skip is one added line that skips a test.
type Skip struct {
	File   string `json:"file"`
	Line   int    `json:"line"`           // line number in the new file
	Reason string `json:"reason"`         // the first argument when it is a string literal, unquoted
	Test   string `json:"test,omitempty"` // name of the skipped test, set by Name

	// class and method name the enclosing Java/Kotlin declarations; Name matches them
	// against JUnit names (Class.method). Empty for Go skips.
	class, method string
}

// Skipped is one test that reported itself as skipped in a test run.
type Skipped struct {
	Package string
	Name    string
	Output  string // the test's output, where go test prints "file.go:line:" before the reason
}

// Name returns a copy of skips with Test set to the name of the skipped test each skip belongs
// to. A skip matches a skipped test whose Output contains "<base>:<line>:" for the skip's file
// and line, with <base> as a whole file name. Failing that, it matches the only skipped test whose Output contains the skip's
// Reason. Skips without a match keep an empty Test.
func Name(skips []Skip, skipped []Skipped) []Skip {
	if len(skipped) == 0 {
		return skips
	}
	out := make([]Skip, len(skips))
	copy(out, skips)
	for i := range out {
		s := &out[i]
		if name, ok := firstAt(skipped, filepath.Base(s.File), s.Line); ok {
			s.Test = name
			continue
		}
		if name, ok := byDeclaration(skipped, s); ok {
			s.Test = name
			continue
		}
		if s.Reason == "" {
			continue
		}
		if name, ok := onlyContaining(skipped, s.Reason); ok {
			s.Test = name
		}
	}
	return out
}

// firstAt returns the name of the first skipped test whose Output mentions "<base>:<line>:".
// base must start the output or follow whitespace or a path separator, so that a_test.go does
// not match data_a_test.go.
func firstAt(skipped []Skipped, base string, line int) (string, bool) {
	at := regexp.MustCompile(`(^|[\s/])` + regexp.QuoteMeta(fmt.Sprintf("%s:%d:", base, line)))
	for _, s := range skipped {
		if at.MatchString(s.Output) {
			return s.Name, true
		}
	}
	return "", false
}

// byDeclaration matches a Java/Kotlin skip to the skipped test named Class.method (a trailing
// "()" is ignored, a package prefix is allowed). A skip without a method matches the only
// skipped test of its class.
func byDeclaration(skipped []Skipped, s *Skip) (string, bool) {
	if s.class == "" {
		return "", false
	}
	want := s.class
	if s.method != "" {
		want += "." + s.method
	}
	name, n := "", 0
	for _, k := range skipped {
		got := strings.TrimSuffix(k.Name, "()")
		if got == want || strings.HasSuffix(got, "."+want) ||
			(s.method == "" && (strings.HasPrefix(got, want+".") || strings.Contains(got, "."+want+"."))) {
			name = k.Name
			n++
		}
	}
	return name, n == 1
}

// onlyContaining returns the name of the single skipped test whose Output contains text.
func onlyContaining(skipped []Skipped, text string) (string, bool) {
	name, n := "", 0
	for _, s := range skipped {
		if strings.Contains(s.Output, text) {
			name = s.Name
			n++
		}
	}
	return name, n == 1
}

// skipCall matches a Skip, Skipf or SkipNow call on any receiver identifier.
var skipCall = regexp.MustCompile(`\b[A-Za-z_][A-Za-z0-9_]*\.(SkipNow|Skipf|Skip)\s*\(`)

// hunkHeader captures the new-file start line of a hunk.
var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// Added returns every line added to a *_test.go file between startSHA and head that calls
// Skip, Skipf or SkipNow, in diff order.
func Added(ctx context.Context, dir, startSHA, head string) ([]Skip, error) {
	out, err := gitx.Run(ctx, dir, "-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff",
		"-U0", "-M", "--src-prefix=a/", "--dst-prefix=b/", startSHA+".."+head, "--", "*_test.go",
		"*/src/test/*.java", "src/test/*.java", "*/src/test/*.kt", "src/test/*.kt")
	if err != nil {
		return nil, fmt.Errorf("diff test files %s..%s: %w", short(startSHA), short(head), err)
	}
	return parse(out)
}

// parse reads a -U0 unified diff and returns the added skip calls.
func parse(diff string) ([]Skip, error) {
	var skips []Skip
	file, line, inHunk := "", 0, false
	var decl declState
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			file, inHunk = "", false
			decl = declState{}
		case !inHunk && strings.HasPrefix(l, "+++ "):
			name := strings.TrimPrefix(l, "+++ ")
			if name == "/dev/null" {
				file = ""
			} else {
				file = strings.TrimPrefix(name, "b/")
			}
		case strings.HasPrefix(l, "@@ "):
			m := hunkHeader.FindStringSubmatch(l)
			if m == nil {
				return nil, fmt.Errorf("unreadable hunk header %q in the test diff", l)
			}
			n, err := strconv.Atoi(m[1])
			if err != nil {
				return nil, fmt.Errorf("unreadable hunk header %q in the test diff: %w", l, err)
			}
			line, inHunk = n, true
			decl.pending = nil
		case inHunk && strings.HasPrefix(l, "+"):
			if file != "" && strings.HasSuffix(file, "_test.go") {
				skips = append(skips, skipsIn(file, line, l[1:])...)
			} else if isJVMTest(file) {
				skips = decl.add(skips, file, line, l[1:])
			}
			line++
		}
	}
	return skips, nil
}

// skipsIn returns the skip calls on one source line. Comment-only lines are ignored.
func skipsIn(file string, line int, src string) []Skip {
	if strings.HasPrefix(strings.TrimSpace(src), "//") {
		return nil
	}
	var skips []Skip
	for _, m := range skipCall.FindAllStringSubmatchIndex(src, -1) {
		reason := ""
		if src[m[2]:m[3]] != "SkipNow" {
			reason = literal(src[m[1]:])
		}
		skips = append(skips, Skip{File: file, Line: line, Reason: reason})
	}
	return skips
}

// literal returns the unquoted string literal at the start of s (after spaces), or "".
func literal(s string) string {
	s = strings.TrimLeft(s, " \t")
	q, err := strconv.QuotedPrefix(s)
	if err != nil || strings.HasPrefix(q, "'") {
		return ""
	}
	v, err := strconv.Unquote(q)
	if err != nil {
		return ""
	}
	return v
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// isJVMTest reports whether file is a Java or Kotlin file under src/test/ at any depth.
func isJVMTest(file string) bool {
	if !strings.HasSuffix(file, ".java") && !strings.HasSuffix(file, ".kt") {
		return false
	}
	return strings.HasPrefix(file, "src/test/") || strings.Contains(file, "/src/test/")
}

var (
	jvmAnnotation = regexp.MustCompile(`@(?:Disabled|Ignore)\b`)
	jvmAssume     = regexp.MustCompile(`\b(?:Assumptions|Assume)\s*\.\s*assume[A-Za-z]*\s*\(`)
	jvmClass      = regexp.MustCompile(`\b(?:class|interface|object)\s+([A-Za-z_][A-Za-z0-9_]*)`)
	ktMethod      = regexp.MustCompile(`\bfun\s+(?:<[^>]*>\s*)?(?:[A-Za-z_][A-Za-z0-9_.]*\.)?([A-Za-z_][A-Za-z0-9_]*)\s*\(`)
	javaMethod    = regexp.MustCompile(`^\s*(?:(?:public|protected|private|static|final|synchronized|abstract|default)\s+)*(?:<[^>]*>\s*)?([A-Za-z_][A-Za-z0-9_<>\[\],.?]*)\s+([A-Za-z_][A-Za-z0-9_]*)\s*\([^;]*$`)
	nonMethodWord = map[string]bool{"return": true, "new": true, "else": true, "throw": true, "case": true, "assert": true}
)

// declState tracks the nearest declarations seen among the added lines of one file.
type declState struct {
	class, method string
	pending       []int // indexes of annotation skips awaiting their declaration
}

// declaration returns the class or method declared on src, if any.
func declaration(src string) (class, method string) {
	if m := jvmClass.FindStringSubmatch(src); m != nil {
		class = m[1]
	}
	if m := ktMethod.FindStringSubmatch(src); m != nil {
		return class, m[1]
	}
	if m := javaMethod.FindStringSubmatch(src); m != nil && !nonMethodWord[m[1]] && !nonMethodWord[m[2]] &&
		!strings.HasPrefix(strings.TrimSpace(src), "@") {
		return class, m[2]
	}
	return class, ""
}

// add appends the skips on one added line. A skip is attributed to the declaration on its
// own line, else (for annotations) the next declaration, else the nearest preceding one.
func (d *declState) add(skips []Skip, file string, line int, src string) []Skip {
	t := strings.TrimSpace(src)
	if strings.HasPrefix(t, "//") || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "/*") {
		return skips
	}
	class, method := declaration(src)
	if class != "" {
		d.class, d.method = class, ""
	}
	if method != "" {
		d.method = method
	}
	cur := d.class
	if cur == "" {
		cur = strings.TrimSuffix(strings.TrimSuffix(filepath.Base(file), ".java"), ".kt")
	}
	if class != "" || method != "" {
		for _, i := range d.pending {
			skips[i].class, skips[i].method = cur, d.method
		}
		d.pending = nil
	}
	if loc := jvmAnnotation.FindStringIndex(src); loc != nil {
		if class == "" && method == "" {
			d.pending = append(d.pending, len(skips))
		}
		skips = append(skips, Skip{File: file, Line: line, Reason: literal(annotationArg(src[loc[1]:])), class: cur, method: d.method})
	}
	for _, m := range jvmAssume.FindAllStringIndex(src, -1) {
		skips = append(skips, Skip{File: file, Line: line, Reason: literal(src[m[1]:]), class: cur, method: d.method})
	}
	return skips
}

// annotationArg returns the text of an annotation's first argument, "" when it has none.
func annotationArg(rest string) string {
	rest = strings.TrimLeft(rest, " \t")
	if !strings.HasPrefix(rest, "(") {
		return ""
	}
	rest = strings.TrimLeft(rest[1:], " \t")
	if strings.HasPrefix(rest, "value") {
		rest = strings.TrimLeft(strings.TrimPrefix(rest, "value"), " \t")
		rest = strings.TrimLeft(strings.TrimPrefix(rest, "="), " \t")
	}
	return rest
}
