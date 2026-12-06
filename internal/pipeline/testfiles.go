package pipeline

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
)

var (
	testFilesGoFail = regexp.MustCompile(`^\s*--- FAIL: (\S+) \(`)
	testFilesGoPkg  = regexp.MustCompile(`^(?:FAIL|ok)\s*\t(\S+)`)
)

// testFiles maps each of tests, failing tests of the gate command cmd as gate.FailedTests
// names them, to the worktree-relative slash path of the file that defines it in dir.
//
// A Go test is looked up in the *_test.go files of its package's directory, found from the
// package's import path relative to the module path in dir/go.mod, as the file declaring
// `func <TopLevelName>(`. A JUnit test is looked up as <SimpleClass>.java or .kt under a
// src/test/ directory. ok is false when any test cannot be located in exactly one file: a
// check that cannot decide fails.
func testFiles(ctx context.Context, dir string, cmd gate.CmdResult, tests []string) (map[string]string, bool) {
	if len(tests) == 0 {
		return nil, false
	}
	var goPkgs map[string][]string // test -> import paths, for Go tests
	junit := map[string][]string{} // test -> classes, for JUnit tests
	if cmd.Tests != nil {
		goPkgs = map[string][]string{}
		for _, tc := range cmd.Tests.Failed {
			name := tc.Name
			switch strings.ToLower(path.Ext(tc.File)) {
			case ".json":
				goPkgs[name] = append(goPkgs[name], tc.Package)
			case ".xml":
				junit[name] = append(junit[name], tc.Package)
			}
		}
	} else {
		b, err := os.ReadFile(cmd.LogPath)
		if err != nil {
			return nil, false
		}
		goPkgs = testFilesGoLog(string(b))
	}
	var module string
	out := map[string]string{}
	for _, test := range tests {
		if ctx.Err() != nil {
			return nil, false
		}
		var files []string
		switch {
		case len(goPkgs[test]) > 0:
			if module == "" {
				if module = testFilesModule(dir); module == "" {
					return nil, false
				}
			}
			for _, pkg := range goPkgs[test] {
				f, ok := testFilesGo(dir, module, pkg, test)
				if !ok {
					return nil, false
				}
				files = append(files, f)
			}
		case len(junit[test]) > 0:
			for _, class := range junit[test] {
				f, ok := testFilesJUnit(ctx, dir, class)
				if !ok {
					return nil, false
				}
				files = append(files, f)
			}
		default:
			return nil, false
		}
		slices.Sort(files)
		if files = slices.Compact(files); len(files) != 1 {
			return nil, false
		}
		out[test] = files[0]
	}
	return out, true
}

// testFilesGoLog maps each failing test in go test text output to the packages whose FAIL
// line follows it.
func testFilesGoLog(log string) map[string][]string {
	out := map[string][]string{}
	var pending []string
	for _, line := range strings.Split(log, "\n") {
		if m := testFilesGoFail.FindStringSubmatch(line); m != nil {
			pending = append(pending, m[1])
			continue
		}
		m := testFilesGoPkg.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.HasPrefix(line, "FAIL") {
			for _, t := range pending {
				out[t] = append(out[t], m[1])
			}
		}
		pending = nil
	}
	return out
}

// testFilesModule returns the module path declared in dir/go.mod, or "" when there is none.
func testFilesModule(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}

// testFilesGo returns the *_test.go file of package pkg (an import path inside module) that
// declares the top-level test of test.
func testFilesGo(dir, module, pkg, test string) (string, bool) {
	rel := ""
	switch {
	case pkg == module:
		rel = "."
	case strings.HasPrefix(pkg, module+"/"):
		rel = strings.TrimPrefix(pkg, module+"/")
	default:
		return "", false
	}
	// An external test package (pkg_test) lives in the same directory.
	rel = strings.TrimSuffix(rel, "_test")
	top, _, _ := strings.Cut(test, "/")
	decl := "func " + top + "("
	matches, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(rel), "*_test.go"))
	if err != nil {
		return "", false
	}
	var found []string
	for _, m := range matches {
		b, err := os.ReadFile(m)
		if err != nil {
			return "", false
		}
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, decl) {
				found = append(found, m)
				break
			}
		}
	}
	if len(found) != 1 {
		return "", false
	}
	r, err := filepath.Rel(dir, found[0])
	if err != nil {
		return "", false
	}
	return filepath.ToSlash(r), true
}

// testFilesJUnit returns the one <SimpleClass>.java or .kt file under a src/test/ directory
// of dir for the JUnit class name class.
func testFilesJUnit(ctx context.Context, dir, class string) (string, bool) {
	simple := class
	if i := strings.LastIndex(simple, "."); i >= 0 {
		simple = simple[i+1:]
	}
	// A nested class is defined in its outer class's file.
	simple, _, _ = strings.Cut(simple, "$")
	if simple == "" {
		return "", false
	}
	var found []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			if p != dir && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if name != simple+".java" && name != simple+".kt" {
			return nil
		}
		r, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		r = filepath.ToSlash(r)
		if strings.Contains("/"+r, "/src/test/") {
			found = append(found, r)
		}
		return nil
	})
	if err != nil || len(found) != 1 {
		return "", false
	}
	return found[0], true
}
