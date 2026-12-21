package repotest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

// The go test cache keys a package's result on what its tests read: the value of every
// environment variable they look up (taken from the go command's own environment, so a
// TestMain that sets or unsets it does not help) and the absolute path and modification time of
// every repository file they open or stat. A test of config, doctor or repotest that reads such
// an input reruns in every fresh worktree of the same commit, so in every gate. These tests scan
// the test files of those packages for the inputs known to differ between worktrees or runs.
// repotest reads the repository through repoFS, embedded by the module root, and never by path.

// cacheInputsVaryingEnv names the environment variables whose value differs per worktree,
// attempt or run, with what sets them.
var cacheInputsVaryingEnv = map[string]string{
	"HOME":                    "the user's home",
	"PWD":                     "the checkout the test runs in",
	"TMPDIR":                  "each agent attempt's own temporary directory",
	"GOTMPDIR":                "the go command's temporary directory",
	"USER":                    "the user",
	"LOGNAME":                 "the user",
	"MILL_ATTEMPT":            "each gate or agent attempt (host.AttemptEnv)",
	"MILL_TEST_REPORT_DIR":    "each gate run's report directory",
	"MILL_GATE_CHANGED_FILES": "each gate run's changed-files list",
}

// cacheInputsVaryingCalls names the os functions that look up a varying variable themselves.
var cacheInputsVaryingCalls = map[string]string{
	"Getwd":         "reads PWD, the path of the checkout",
	"UserHomeDir":   "reads HOME",
	"UserCacheDir":  "reads HOME or XDG_CACHE_HOME",
	"UserConfigDir": "reads HOME or XDG_CONFIG_HOME",
	"TempDir":       "reads TMPDIR (use t.TempDir, whose TMPDIR read is the same in every gate)",
	"ExpandEnv":     "reads the variables named in its argument",
}

// cacheInputsPackages are the packages whose tests must hit the cache in a fresh worktree.
var cacheInputsPackages = []string{"internal/config", "internal/doctor", "internal/repotest"}

// cacheInputsAllowedPaths are the path literals that leave a package directory on purpose, by
// file, with why they are no cache input.
var cacheInputsAllowedPaths = map[string]map[string]string{
	"internal/repotest/cache_inputs_test.go": {
		"..":  "the scan's own test for a path that leaves the package",
		"../": "the scan's own test for a path that leaves the package",
	},
	"internal/repotest/root_test.go": {
		repoModuleDir: "repoModuleDir: the -C argument of the git subprocess of repoGitModes; only git reads it, and a subprocess's reads are no cache inputs",
	},
}

// cacheInputsFinding is one read of a varying input.
type cacheInputsFinding struct {
	Loc  string // path:line relative to the repository root
	What string
}

func (f cacheInputsFinding) String() string { return f.Loc + ": " + f.What }

// cacheInputsScanSource reports the varying inputs read by the Go source src, named name in
// the findings. checkRepoPaths also reports path literals that leave the package directory.
func cacheInputsScanSource(name string, src []byte, checkRepoPaths bool) ([]cacheInputsFinding, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	osName, filepathName := "", ""
	for _, imp := range f.Imports {
		p, _ := strconv.Unquote(imp.Path.Value)
		local := p[strings.LastIndex(p, "/")+1:]
		if imp.Name != nil {
			local = imp.Name.Name
		}
		switch p {
		case "os":
			osName = local
		case "path/filepath":
			filepathName = local
		}
	}
	consts := cacheInputsStringConsts(f)
	var out []cacheInputsFinding
	add := func(pos token.Pos, what string) {
		out = append(out, cacheInputsFinding{Loc: fmt.Sprintf("%s:%d", name, fset.Position(pos).Line), What: what})
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if n.Body != nil {
				for _, pos := range cacheInputsRelativeDirs(n.Body, consts) {
					add(pos, "relative exec.Cmd Dir: os.StartProcess stats it (a repository directory, whose modification time differs per worktree) and, with a nil Env, os/exec calls os.Getwd, which reads PWD; pass the directory to the command instead (git -C, see repoGitModes)")
				}
			}
		case *ast.CallExpr:
			sel, ok := n.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if filepathName != "" && pkg.Name == filepathName && sel.Sel.Name == "Abs" {
				add(n.Pos(), "filepath.Abs calls os.Getwd for a relative path, which reads PWD, the path of the checkout; build the path under t.TempDir")
				return true
			}
			if osName == "" || pkg.Name != osName {
				return true
			}
			fn := sel.Sel.Name
			if fn == "Getenv" || fn == "LookupEnv" {
				if len(n.Args) != 1 {
					return true
				}
				lit, ok := n.Args[0].(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				v, err := strconv.Unquote(lit.Value)
				if err != nil {
					return true
				}
				if why, bad := cacheInputsVaryingEnv[v]; bad {
					add(n.Pos(), fmt.Sprintf("os.%s(%q) reads a variable that differs per worktree or run (%s); set it with t.Setenv instead of reading it", fn, v, why))
				}
				return true
			}
			if why, bad := cacheInputsVaryingCalls[fn]; bad {
				add(n.Pos(), fmt.Sprintf("os.%s %s; inject the value or build it under t.TempDir", fn, why))
			}
		case *ast.BasicLit:
			if !checkRepoPaths || n.Kind != token.STRING {
				return true
			}
			v, err := strconv.Unquote(n.Value)
			if err != nil {
				return true
			}
			if _, ok := cacheInputsAllowedPaths[name][v]; ok {
				return true
			}
			if v == ".." || strings.HasPrefix(v, "../") {
				add(n.Pos(), fmt.Sprintf("path %q leaves the package directory: go test hashes a repository file by its absolute path and modification time, so the result never matches in another worktree; embed the file in the package that owns it or write a fixture under t.TempDir", v))
			}
		}
		return true
	})
	return out, nil
}

// cacheInputsStringConsts returns the string constants declared at the top level of f.
func cacheInputsStringConsts(f *ast.File) map[string]string {
	consts := map[string]string{}
	for _, d := range f.Decls {
		gd, ok := d.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, id := range vs.Names {
				if i >= len(vs.Values) {
					continue
				}
				if lit, ok := vs.Values[i].(*ast.BasicLit); ok && lit.Kind == token.STRING {
					if v, err := strconv.Unquote(lit.Value); err == nil {
						consts[id.Name] = v
					}
				}
			}
		}
	}
	return consts
}

// cacheInputsRelativeDirs returns the positions in body of assignments `x.Dir = d` where d is
// a relative path (a string literal or a constant of the file), so a directory of the checkout.
func cacheInputsRelativeDirs(body *ast.BlockStmt, consts map[string]string) []token.Pos {
	var out []token.Pos
	ast.Inspect(body, func(n ast.Node) bool {
		as, ok := n.(*ast.AssignStmt)
		if !ok || len(as.Lhs) != len(as.Rhs) {
			return true
		}
		for i, lhs := range as.Lhs {
			sel, ok := lhs.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Dir" {
				continue
			}
			v, ok := "", false
			switch r := as.Rhs[i].(type) {
			case *ast.BasicLit:
				if r.Kind == token.STRING {
					v, _ = strconv.Unquote(r.Value)
					ok = true
				}
			case *ast.Ident:
				v, ok = consts[r.Name]
			}
			if ok && v != "" && !strings.HasPrefix(v, "/") {
				out = append(out, as.Pos())
			}
		}
		return true
	})
	return out
}

// cacheInputsScanPackage scans the *_test.go files of dir in fsys, in sorted order. It fails
// when the directory holds no test file, so a wrong path cannot pass.
func cacheInputsScanPackage(fsys fs.FS, dir string, checkRepoPaths bool) ([]cacheInputsFinding, error) {
	matches, err := fs.Glob(fsys, dir+"/*_test.go")
	if err != nil {
		return nil, fmt.Errorf("list the test files of %s: %w", dir, err)
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%s holds no *_test.go file: the scan would check nothing; fix the package list", dir)
	}
	slices.Sort(matches)
	var out []cacheInputsFinding
	for _, m := range matches {
		src, err := fs.ReadFile(fsys, m)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", m, err)
		}
		found, err := cacheInputsScanSource(m, src, checkRepoPaths)
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
	}
	return out, nil
}

func TestCacheInputsConfigDoctorAndRepotestTestsReadNothingThatDiffersPerWorktree(t *testing.T) {
	for _, dir := range cacheInputsPackages {
		findings, err := cacheInputsScanPackage(repoFS, dir, true)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range findings {
			t.Errorf("%s", f)
		}
	}
}

// The scan of repotest reports the reads it did before it read the repository through repoFS.
func TestCacheInputsScanFindsTheCheckoutPathReadOfRepotest(t *testing.T) {
	src := `package repotest

import (
	"io/fs"
	"os"
	"testing"
)

func repoRoot(t testing.TB) string {
	dir, _ := os.Getwd()
	return dir
}

func TestReadme(t *testing.T) {
	_, _ = os.ReadFile("../../README.md")
	_, _ = os.ReadFile(filepath.Join(repoRoot(t), "Makefile"))
	_ = "../.."
}
`
	// root_test.go before its git subprocess got the module root through -C, beside the fixed one.
	root := `package repotest

const repoModuleDir = "../.."

func gitModes() {
	cmd := exec.Command("git", "ls-files", "--stage")
	cmd.Dir = repoModuleDir
	_, _ = cmd.Output()
}

func gitModesFixed() {
	cmd := exec.Command("git", "-C", repoModuleDir, "ls-files", "--stage")
	cmd.Dir = t.TempDir()
	_, _ = cmd.Output()
}
`
	fsys := fstest.MapFS{
		"internal/repotest/old_test.go":  {Data: []byte(src)},
		"internal/repotest/root_test.go": {Data: []byte(root)},
	}
	findings, err := cacheInputsScanPackage(fsys, "internal/repotest", true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, f.Loc+" "+strings.Fields(f.What)[0])
	}
	want := []string{
		"internal/repotest/old_test.go:10 os.Getwd",
		"internal/repotest/old_test.go:15 path",
		"internal/repotest/old_test.go:17 path",
		"internal/repotest/root_test.go:7 relative",
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCacheInputsScanFindsEachVaryingInput(t *testing.T) {
	src := `package p

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestX(t *testing.T) {
	_ = os.Getenv("HOME")
	_, _ = os.LookupEnv("TMPDIR")
	_, _ = os.Getwd()
	_, _ = filepath.Abs("x")
	_, _ = os.ReadFile(filepath.Join("..", "profile", "go.toml"))
	_, _ = os.ReadFile("../../docs/GUIDE.md")
	_ = os.Getenv("PATH")
	_ = os.Getenv(name)
	_ = t.TempDir()
	_ = ` + "`" + `test_reports = ["../x"]` + "`" + `
}
`
	findings, err := cacheInputsScanSource("internal/p/x_test.go", []byte(src), true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range findings {
		got = append(got, f.Loc+" "+strings.Fields(f.What)[0])
	}
	want := []string{
		`internal/p/x_test.go:11 os.Getenv("HOME")`,
		`internal/p/x_test.go:12 os.LookupEnv("TMPDIR")`,
		`internal/p/x_test.go:13 os.Getwd`,
		`internal/p/x_test.go:14 filepath.Abs`,
		`internal/p/x_test.go:15 path`,
		`internal/p/x_test.go:16 path`,
	}
	if !slices.Equal(got, want) {
		t.Errorf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestCacheInputsScanFailsOnADirectoryWithoutTests(t *testing.T) {
	if _, err := cacheInputsScanPackage(os.DirFS(t.TempDir()), "internal/none", true); err == nil {
		t.Fatal("scan of a directory without test files succeeded; want an error")
	}
}
