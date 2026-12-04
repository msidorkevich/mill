// Package skiptest finds the test skips a change adds, as described by the configured
// skip_patterns, so a task that silences a test instead of fixing it is on record.
package skiptest

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
)

// Skip is one added line that skips a test.
type Skip struct {
	File   string `json:"file"`
	Line   int    `json:"line"`           // line number in the new file
	Reason string `json:"reason"`         // the first argument when it is a string literal, unquoted
	Test   string `json:"test,omitempty"` // name of the skipped test, set by Name

	// class and method name the enclosing declarations found by the pattern's declarations;
	// Name matches them against JUnit names (Class.method). Empty without declarations.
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

// byDeclaration matches a skip with declarations to the skipped test named Class.method (a trailing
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

// hunkHeader captures the new-file start line of a hunk.
var hunkHeader = regexp.MustCompile(`^@@ -\d+(?:,\d+)? \+(\d+)(?:,\d+)? @@`)

// Pattern is a config.SkipPattern compiled for scanning.
type Pattern struct {
	files        []*regexp.Regexp // the Files pathspecs as regexps over the whole path
	pattern      *regexp.Regexp
	comments     []string
	declarations []*regexp.Regexp
	notMethods   map[string]bool
	nextDecl     bool
}

// Compile compiles the skip patterns of a config. It fails on a pattern or declaration that
// does not compile, or a pattern without files.
func Compile(patterns []config.SkipPattern) ([]Pattern, error) {
	out := make([]Pattern, 0, len(patterns))
	for i, sp := range patterns {
		p := Pattern{pattern: sp.PatternRegexp(), comments: sp.Comments, notMethods: map[string]bool{}, nextDecl: sp.NextDeclaration}
		if p.pattern == nil {
			return nil, fmt.Errorf("skip_patterns[%d]: pattern %q does not compile; fix it in the mill config", i, sp.Pattern)
		}
		if len(sp.Files) == 0 {
			return nil, fmt.Errorf("skip_patterns[%d]: no files; list the pathspecs to scan in the mill config", i)
		}
		for _, f := range sp.Files {
			p.files = append(p.files, pathspecRegexp(f))
		}
		for j, d := range sp.DeclarationRegexps() {
			if d == nil {
				return nil, fmt.Errorf("skip_patterns[%d]: declaration %q does not compile; fix it in the mill config", i, sp.Declarations[j])
			}
			p.declarations = append(p.declarations, d)
		}
		for _, n := range sp.NotMethods {
			p.notMethods[n] = true
		}
		out = append(out, p)
	}
	return out, nil
}

// pathspecRegexp converts a git glob pathspec to a regexp over a repository-relative path.
// As in git, '*' and '?' also match '/', and a pathspec without wildcards matches the path
// itself and everything under it.
func pathspecRegexp(spec string) *regexp.Regexp {
	if !strings.ContainsAny(spec, "*?[") {
		spec = strings.TrimSuffix(spec, "/")
		return regexp.MustCompile(`^` + regexp.QuoteMeta(spec) + `(?:/.*)?$`)
	}
	var b strings.Builder
	b.WriteString(`^`)
	for i := 0; i < len(spec); i++ {
		switch c := spec[i]; c {
		case '*':
			b.WriteString(`.*`)
		case '?':
			b.WriteString(`.`)
		case '[':
			end := strings.IndexByte(spec[i+1:], ']')
			if end < 0 {
				b.WriteString(`\[`)
				continue
			}
			class := spec[i+1 : i+1+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + strings.ReplaceAll(class, `\`, `\\`) + "]")
			i += end + 1
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString(`$`)
	re, err := regexp.Compile(b.String())
	if err != nil {
		return regexp.MustCompile(`^` + regexp.QuoteMeta(spec) + `$`)
	}
	return re
}

func (p *Pattern) matchesFile(file string) bool {
	for _, f := range p.files {
		if f.MatchString(file) {
			return true
		}
	}
	return false
}

// Added returns every line added between startSHA and head, in a file matching one of the
// patterns' files, that matches that pattern, in diff order. Without patterns it returns nil
// and runs no git command.
func Added(ctx context.Context, dir, startSHA, head string, patterns []config.SkipPattern) ([]Skip, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	pats, err := Compile(patterns)
	if err != nil {
		return nil, err
	}
	args := []string{"-c", "core.quotePath=false", "diff", "--no-color", "--no-ext-diff",
		"-U0", "-M", "--src-prefix=a/", "--dst-prefix=b/", startSHA + ".." + head, "--"}
	seen := map[string]bool{}
	for _, sp := range patterns {
		for _, f := range sp.Files {
			if !seen[f] {
				seen[f] = true
				args = append(args, f)
			}
		}
	}
	out, err := gitx.Run(ctx, dir, args...)
	if err != nil {
		return nil, fmt.Errorf("diff test files %s..%s: %w", short(startSHA), short(head), err)
	}
	return parse(out, pats)
}

// parse reads a -U0 unified diff and returns the added skips.
func parse(diff string, pats []Pattern) ([]Skip, error) {
	var skips []Skip
	file, line, inHunk := "", 0, false
	var decls []declState // one per pattern, for the current file
	for _, l := range strings.Split(diff, "\n") {
		switch {
		case strings.HasPrefix(l, "diff --git "):
			file, inHunk = "", false
			decls = make([]declState, len(pats))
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
			for i := range decls {
				decls[i].pending = nil
			}
		case inHunk && strings.HasPrefix(l, "+"):
			if file != "" {
				for i := range pats {
					if pats[i].matchesFile(file) {
						skips = decls[i].add(skips, &pats[i], file, line, l[1:])
					}
				}
			}
			line++
		}
	}
	return skips, nil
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

// declState tracks the nearest declarations seen among the added lines of one file.
type declState struct {
	class, method string
	pending       []int // indexes of skips awaiting their declaration
}

// declaration returns the class or method declared on src, if any. A method named in the
// pattern's not_methods, or a declaration with another group naming one, is no method.
func (p *Pattern) declaration(src string) (class, method string) {
	for _, re := range p.declarations {
		m := re.FindStringSubmatch(src)
		if m == nil {
			continue
		}
		c, meth, rejected := "", "", false
		for i, name := range re.SubexpNames() {
			switch {
			case name == "class":
				c = m[i]
			case name == "method":
				meth = m[i]
				rejected = rejected || p.notMethods[m[i]]
			case i > 0 && name != "":
				rejected = rejected || p.notMethods[m[i]]
			}
		}
		if class == "" {
			class = c
		}
		if method == "" && !rejected {
			method = meth
		}
	}
	return class, method
}

// add appends the skips on one added line. With declarations, a skip is attributed to the
// declaration on its own line, else (with next_declaration) the next declaration, else the
// nearest preceding one; the class defaults to the file's base name without its extension.
func (d *declState) add(skips []Skip, p *Pattern, file string, line int, src string) []Skip {
	t := strings.TrimSpace(src)
	for _, c := range p.comments {
		if c != "" && strings.HasPrefix(t, c) {
			return skips
		}
	}
	var class, method, cur string
	if len(p.declarations) > 0 {
		class, method = p.declaration(src)
		if class != "" {
			d.class, d.method = class, ""
		}
		if method != "" {
			d.method = method
		}
		cur = d.class
		if cur == "" {
			b := filepath.Base(file)
			cur = strings.TrimSuffix(b, filepath.Ext(b))
		}
		if class != "" || method != "" {
			for _, i := range d.pending {
				skips[i].class, skips[i].method = cur, d.method
			}
			d.pending = nil
		}
	}
	for _, m := range p.pattern.FindAllStringIndex(src, -1) {
		s := Skip{File: file, Line: line, Reason: literal(argument(src[m[1]:]))}
		if len(p.declarations) > 0 {
			if p.nextDecl && class == "" && method == "" {
				d.pending = append(d.pending, len(skips))
			}
			s.class, s.method = cur, d.method
		}
		skips = append(skips, s)
	}
	return skips
}

// argument returns the text after a skip match with a leading "(" and "value =" skipped.
func argument(rest string) string {
	rest = strings.TrimLeft(rest, " \t")
	rest = strings.TrimLeft(strings.TrimPrefix(rest, "("), " \t")
	if v, ok := strings.CutPrefix(rest, "value"); ok {
		if v = strings.TrimLeft(v, " \t"); strings.HasPrefix(v, "=") {
			rest = strings.TrimLeft(v[1:], " \t")
		}
	}
	return rest
}
