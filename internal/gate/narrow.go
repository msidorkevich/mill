package gate

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
)

// gradleResultsDir is the part of a Gradle JUnit report's path that follows its project's
// directory.
const gradleResultsDir = "build/test-results/"

// NarrowCommand builds a command that runs only the failed tests of cmd, through rule. ok is
// false, so the caller runs cmd whole, when rule is nil, no test failed, any failure has no
// test name (a package failed) or no {args} can be found.
//
// {tests} becomes the expansions of rule.Test, one per test, when rule.Test is set; otherwise
// the shell-quoted ^(A|B)$ alternation of the top-level test names. {args} becomes, in order
// of preference: the expansions of rule.Module, one per module, when it is set and every
// failure's module can be read from its report file; the sorted Go package paths of the
// failures when all are known; the args group of rule.Match when cmd matches it and not
// rule.Except.
func NarrowCommand(rule *config.RerunRule, cmd string, failed []TestCase) (string, bool) {
	if rule == nil || len(failed) == 0 {
		return "", false
	}
	for _, tc := range failed {
		if tc.Name == "" {
			return "", false // a package failed without a failing test: nothing narrower to run
		}
	}
	args, ok := narrowArgs(rule, cmd, failed)
	if !ok {
		return "", false
	}
	var tests string
	if rule.Test != "" {
		var names []string
		for _, tc := range failed {
			names = append(names, tc.Name)
		}
		slices.Sort(names)
		var parts []string
		for _, n := range slices.Compact(names) {
			q := shellQuote(n)
			parts = append(parts, strings.NewReplacer("'{test}'", q, "{test}", q).Replace(rule.Test))
		}
		tests = strings.Join(parts, " ")
	} else {
		var top []string
		for _, tc := range failed {
			name, _, _ := strings.Cut(tc.Name, "/")
			top = append(top, regexp.QuoteMeta(name))
		}
		slices.Sort(top)
		top = slices.Compact(top)
		tests = shellQuote("^(" + strings.Join(top, "|") + ")$")
	}
	// A template that quotes the placeholder itself ('{tests}') gets the same single quoting.
	// Per-test expansions are quoted already, so the quotes around them go.
	return strings.NewReplacer("'{tests}'", tests, "{tests}", tests, "{args}", args).Replace(rule.Cmd), true
}

// narrowArgs returns what {args} becomes for NarrowCommand; ok is false when nothing fits.
func narrowArgs(rule *config.RerunRule, cmd string, failed []TestCase) (string, bool) {
	if rule.Module != "" {
		if mods, ok := gradleModules(failed); ok {
			var parts []string
			for _, m := range mods {
				if m == "" {
					parts = append(parts, "test") // the root project
					continue
				}
				parts = append(parts, strings.ReplaceAll(rule.Module, "{module}", m))
			}
			return strings.Join(parts, " "), true
		}
	}
	if pkgs, ok := goPackages(failed); ok {
		return strings.Join(pkgs, " "), true
	}
	match := rule.MatchRegexp()
	if match == nil {
		return "", false
	}
	m := match.FindStringSubmatch(cmd)
	idx := match.SubexpIndex("args")
	if m == nil || idx < 0 {
		return "", false
	}
	if rule.Except != "" {
		except := rule.ExceptRegexp()
		if except == nil || except.MatchString(cmd) {
			return "", false
		}
	}
	return m[idx], true
}

// gradleModules returns the sorted, unique Gradle project paths (a:b) of the failures, read
// from their report files' worktree-relative paths; "" is the root project. ok is false when
// any failure's report path is not under a build/test-results directory.
func gradleModules(failed []TestCase) ([]string, bool) {
	var mods []string
	for _, tc := range failed {
		f := path.Clean(tc.File)
		var mod string
		switch {
		case strings.HasPrefix(f, gradleResultsDir):
		case strings.Contains(f, "/"+gradleResultsDir):
			dir, _, _ := strings.Cut(f, "/"+gradleResultsDir)
			if dir == "" || strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, "..") {
				return nil, false
			}
			mod = strings.ReplaceAll(dir, "/", ":")
		default:
			return nil, false
		}
		mods = append(mods, mod)
	}
	slices.Sort(mods)
	return slices.Compact(mods), true
}

// goPackages returns the sorted, unique Go package paths of the failures. ok is false when
// any failure's package is unknown: it did not come from a go test -json report or a JUnit
// report naming an import path.
func goPackages(failed []TestCase) ([]string, bool) {
	var pkgs []string
	for _, tc := range failed {
		if tc.Package == "" || tc.File == "" {
			return nil, false
		}
		if reportKind(tc.File) != "json" && !strings.Contains(tc.Package, "/") {
			return nil, false
		}
		pkgs = append(pkgs, tc.Package)
	}
	slices.Sort(pkgs)
	return slices.Compact(pkgs), true
}

// shellQuote quotes s as one /bin/sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// failedCases returns the failed tests of a command's run: from its test reports when it
// wrote any, from the go test text in its log otherwise, where a package failure becomes a
// TestCase without a name. ok is false when they cannot be read or none failed.
func failedCases(c CmdResult) ([]TestCase, bool) {
	if c.Tests != nil {
		return slices.Clone(c.Tests.Failed), len(c.Tests.Failed) > 0
	}
	keys, ok, err := GoTestFailuresFromLog(c.LogPath)
	if err != nil || !ok {
		return nil, false
	}
	return keysToCases(keys), true
}

// keysToCases turns GoTestFailures keys into TestCases: "pkg:<package>" becomes a case with
// only its Package set.
func keysToCases(keys []string) []TestCase {
	var out []TestCase
	for _, k := range keys {
		if pkg, isPkg := strings.CutPrefix(k, goPkgKey); isPkg {
			out = append(out, TestCase{Package: pkg})
		} else {
			out = append(out, TestCase{Name: k})
		}
	}
	return out
}
