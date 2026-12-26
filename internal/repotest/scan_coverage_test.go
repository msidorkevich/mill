package repotest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"sort"
	"strings"
	"testing"
)

// scanCoverageTarget is the contract-tests.txt package of the scans in this package.
const scanCoverageTarget = "./internal/repotest"

// scanCoverageIsRepoFS reports whether e is repoFS or mill.Files.
func scanCoverageIsRepoFS(e ast.Expr) bool {
	switch x := e.(type) {
	case *ast.Ident:
		return x.Name == "repoFS"
	case *ast.SelectorExpr:
		pkg, ok := x.X.(*ast.Ident)
		return ok && pkg.Name == "mill" && x.Sel.Name == "Files"
	}
	return false
}

// scanCoverageCallName returns "fs.WalkDir" for a selector call and "helper" for a plain call.
func scanCoverageCallName(call *ast.CallExpr) string {
	switch f := call.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		if pkg, ok := f.X.(*ast.Ident); ok {
			return pkg.Name + "." + f.Sel.Name
		}
	}
	return ""
}

// scanCoverageClassify parses the sources (file name to content) and returns the sorted names of
// the top-level Test functions that scan the repository: they walk, glob or list repoFS, pass it
// to a function, or call a package-level function that does. Single-file reads (fs.ReadFile,
// fs.Stat) are not scans.
func scanCoverageClassify(sources map[string]string) ([]string, error) {
	fset := token.NewFileSet()
	bodies := map[string]*ast.BlockStmt{}
	var tests []string
	var names []string
	for name := range sources {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file, err := parser.ParseFile(fset, name, sources[name], 0)
		if err != nil {
			return nil, err
		}
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Body == nil {
				continue
			}
			bodies[fn.Name.Name] = fn.Body
			if strings.HasPrefix(fn.Name.Name, "Test") && strings.HasSuffix(name, "_test.go") {
				tests = append(tests, fn.Name.Name)
			}
		}
	}
	direct := map[string]bool{}
	calls := map[string][]string{}
	for fn, body := range bodies {
		ast.Inspect(body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee := scanCoverageCallName(call)
			if _, local := bodies[callee]; local {
				calls[fn] = append(calls[fn], callee)
			}
			if callee == "fs.ReadFile" || callee == "fs.Stat" {
				return true
			}
			for _, arg := range call.Args {
				if scanCoverageIsRepoFS(arg) {
					direct[fn] = true
				}
			}
			return true
		})
	}
	scans := map[string]bool{}
	var reaches func(fn string, seen map[string]bool) bool
	reaches = func(fn string, seen map[string]bool) bool {
		if direct[fn] {
			return true
		}
		if seen[fn] {
			return false
		}
		seen[fn] = true
		for _, c := range calls[fn] {
			if reaches(c, seen) {
				return true
			}
		}
		return false
	}
	var found []string
	for _, t := range tests {
		if !scans[t] && reaches(t, map[string]bool{}) {
			scans[t] = true
			found = append(found, t)
		}
	}
	sort.Strings(found)
	return found, nil
}

// TestScopedGateRunsEveryRepositoryScan checks that every repository-wide scan of this package is
// on the ./internal/repotest line of scripts/contract-tests.txt, which is all a scoped gate runs.
func TestScopedGateRunsEveryRepositoryScan(t *testing.T) {
	entries, err := fs.ReadDir(repoFS, "internal/repotest")
	if err != nil {
		t.Fatalf("read internal/repotest: %v", err)
	}
	sources := map[string]string{}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".go") {
			sources[e.Name()] = string(repoFile(t, "internal/repotest/"+e.Name()))
		}
	}
	scans, err := scanCoverageClassify(sources)
	if err != nil {
		t.Fatalf("parse internal/repotest: %v", err)
	}
	if len(scans) == 0 {
		t.Fatal("found no repository-wide scan in internal/repotest, so the check cannot decide; fix scanCoverageClassify")
	}
	listed := map[string]bool{}
	for _, line := range strings.Split(string(repoFile(t, "scripts/contract-tests.txt")), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != scanCoverageTarget {
			continue
		}
		names, ok := contractTestNames(fields[1])
		if !ok {
			t.Fatalf("scripts/contract-tests.txt line %q: the regex is not ^Name$ or ^(Name|Name)$", line)
		}
		for _, n := range names {
			listed[n] = true
		}
	}
	for _, scan := range scans {
		if !listed[scan] {
			t.Errorf("%s scans the repository but a scoped gate does not run it: add %s to the %s line of scripts/contract-tests.txt", scan, scan, scanCoverageTarget)
		}
	}
}

// TestRepositoryScanDetectionFindsAWalkOfTheEmbeddedTree runs the classifier on small sources.
func TestRepositoryScanDetectionFindsAWalkOfTheEmbeddedTree(t *testing.T) {
	src := `package repotest

import (
	"io/fs"
	"testing"
	"testing/fstest"
)

func TestDirectWalk(t *testing.T) {
	_ = fs.WalkDir(repoFS, ".", func(string, fs.DirEntry, error) error { return nil })
}

func scanHelper(fsys fs.FS) error { return fs.WalkDir(fsys, ".", nil) }

func viaHelper() error { return scanHelper(repoFS) }

func TestThroughHelper(t *testing.T) { _ = viaHelper() }

func TestSyntheticOnly(t *testing.T) {
	m := fstest.MapFS{}
	_ = fs.WalkDir(m, ".", nil)
	_ = scanHelper(m)
}

func TestSingleFile(t *testing.T) { _, _ = fs.ReadFile(repoFS, "go.mod") }
`
	got, err := scanCoverageClassify(map[string]string{"x_test.go": src})
	if err != nil {
		t.Fatal(err)
	}
	want := "TestDirectWalk,TestThroughHelper"
	if strings.Join(got, ",") != want {
		t.Errorf("scans found = %v, want %s", got, want)
	}
}
