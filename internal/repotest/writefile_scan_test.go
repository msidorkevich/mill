package repotest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// wfsModule is the module whose root the scan starts from.
const wfsModule = "github.com/msidorkevich/mill"

// wfsAllowEntry exempts one call from the scan. Loc is "path:line" (path relative to the
// repository root, with forward slashes); Reason says why the call may write an executable
// without testenv.WriteExecutable or testenv.CopyExecutable.
type wfsAllowEntry struct {
	Loc    string
	Reason string
}

// wfsAllowList holds the calls the scan accepts. It is empty: every test writes executables
// through testenv. An entry that matches no finding fails the scan, so stale entries go.
var wfsAllowList = []wfsAllowEntry{}

// wfsFinding is one os.WriteFile or os.OpenFile call that writes or may write an executable.
type wfsFinding struct {
	Loc    string // path:line relative to the repository root
	Call   string // os.WriteFile or os.OpenFile
	Reason string
}

func (f wfsFinding) String() string {
	return fmt.Sprintf("%s: %s %s; use testenv.WriteExecutable (to write bytes) or testenv.CopyExecutable (to copy a file) instead",
		f.Loc, f.Call, f.Reason)
}

func TestNoTestWritesExecutablesWithOsWriteFile(t *testing.T) {
	root := repoRoot(t)
	mod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains("\n"+string(mod), "\nmodule "+wfsModule+"\n") {
		t.Fatalf("%s/go.mod does not declare module %s: the scan must start from that module's root", root, wfsModule)
	}
	findings, err := wfsScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	kept, stale := wfsApplyAllowList(findings, wfsAllowList)
	for _, f := range kept {
		t.Error(f)
	}
	for _, e := range stale {
		t.Errorf("allow-list entry %s (%s) matches no call: remove it from wfsAllowList", e.Loc, e.Reason)
	}
}

// wfsScanTree scans every *_test.go file under root, skipping .git, .mill, testdata and vendor
// directories, and returns the findings. It fails when it scans no test file, so a broken walk
// cannot pass.
func wfsScanTree(root string) ([]wfsFinding, error) {
	var findings []wfsFinding
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root {
				switch d.Name() {
				case ".git", ".mill", "testdata", "vendor":
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		found, err := wfsScanSource(filepath.ToSlash(rel), src)
		if err != nil {
			return err
		}
		scanned++
		findings = append(findings, found...)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan test files under %s: %w", root, err)
	}
	if scanned == 0 {
		return nil, fmt.Errorf("scanned no *_test.go files under %s: the walk is broken, so nothing was checked", root)
	}
	return findings, nil
}

// wfsScanSource parses one Go file and returns its os.WriteFile and os.OpenFile calls whose
// mode has an execute bit or cannot be evaluated. rel names the file in findings.
func wfsScanSource(rel string, src []byte) ([]wfsFinding, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", rel, err)
	}
	osName := ""
	for _, imp := range file.Imports {
		if p, err := strconv.Unquote(imp.Path.Value); err != nil || p != "os" {
			continue
		}
		osName = "os"
		if imp.Name != nil {
			osName = imp.Name.Name
		}
	}
	if osName == "" || osName == "_" {
		return nil, nil
	}
	var findings []wfsFinding
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		name, ok := wfsOsCall(call, osName)
		if !ok || len(call.Args) < 3 {
			return true
		}
		loc := fmt.Sprintf("%s:%d", rel, fset.Position(call.Pos()).Line)
		mode, ok := wfsEvalMode(call.Args[2])
		switch {
		case !ok:
			findings = append(findings, wfsFinding{Loc: loc, Call: name,
				Reason: "has a mode that cannot be evaluated as a constant (undecidable, so it fails)"})
		case mode&0o111 != 0:
			findings = append(findings, wfsFinding{Loc: loc, Call: name,
				Reason: fmt.Sprintf("writes an executable (mode 0o%o has execute bits)", mode)})
		}
		return true
	})
	return findings, nil
}

// wfsOsCall reports whether call is os.WriteFile or os.OpenFile, with os imported as osName,
// and returns the call's name.
func wfsOsCall(call *ast.CallExpr, osName string) (string, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", false
	}
	pkg, ok := sel.X.(*ast.Ident)
	if !ok {
		return "", false
	}
	if osName == "." || pkg.Name != osName {
		return "", false
	}
	switch sel.Sel.Name {
	case "WriteFile", "OpenFile":
		return "os." + sel.Sel.Name, true
	}
	return "", false
}

// wfsEvalMode evaluates a mode built from integer literals in any base, parentheses and |.
// It reports false for anything else.
func wfsEvalMode(e ast.Expr) (uint64, bool) {
	switch e := e.(type) {
	case *ast.BasicLit:
		if e.Kind != token.INT {
			return 0, false
		}
		v, err := strconv.ParseUint(e.Value, 0, 64)
		return v, err == nil
	case *ast.ParenExpr:
		return wfsEvalMode(e.X)
	case *ast.BinaryExpr:
		if e.Op != token.OR {
			return 0, false
		}
		x, ok := wfsEvalMode(e.X)
		if !ok {
			return 0, false
		}
		y, ok := wfsEvalMode(e.Y)
		return x | y, ok
	}
	return 0, false
}

// wfsApplyAllowList drops findings whose Loc an allow-list entry names and returns the rest,
// plus the entries that matched no finding.
func wfsApplyAllowList(findings []wfsFinding, allow []wfsAllowEntry) ([]wfsFinding, []wfsAllowEntry) {
	used := make([]bool, len(allow))
	var kept []wfsFinding
	for _, f := range findings {
		allowed := false
		for i, e := range allow {
			if e.Loc == f.Loc {
				used[i] = true
				allowed = true
			}
		}
		if !allowed {
			kept = append(kept, f)
		}
	}
	var stale []wfsAllowEntry
	for i, e := range allow {
		if !used[i] {
			stale = append(stale, e)
		}
	}
	return kept, stale
}

// wfsSnippet wraps body in a test file importing os.
func wfsSnippet(body string) []byte {
	return []byte("package x\n\nimport \"os\"\n\nfunc f(mode os.FileMode) {\n" + body + "\n}\n")
}

// wfsWriteTree writes content to rel under root, creating directories as needed.
func wfsWriteTree(t *testing.T, root, rel string, content []byte) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestScanTreeReportsOffendingFile(t *testing.T) {
	root := t.TempDir()
	wfsWriteTree(t, root, "pkg/bad_test.go", wfsSnippet("\tos.WriteFile(\"p\", nil, 0o755)"))
	wfsWriteTree(t, root, "pkg/ok.go", []byte("package pkg\n"))
	findings, err := wfsScanTree(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(findings) != 1 {
		t.Fatalf("findings %v, want one finding", findings)
	}
	want := "pkg/bad_test.go:6: os.WriteFile writes an executable (mode 0o755 has execute bits); use testenv.WriteExecutable (to write bytes) or testenv.CopyExecutable (to copy a file) instead"
	if got := findings[0].String(); got != want {
		t.Fatalf("finding %q, want %q", got, want)
	}
}

func TestScanTreeFailsWithoutTestFiles(t *testing.T) {
	root := t.TempDir()
	wfsWriteTree(t, root, "main.go", []byte("package main\n"))
	findings, err := wfsScanTree(root)
	if err == nil || !strings.Contains(err.Error(), "scanned no *_test.go files") {
		t.Fatalf("findings %v, error %v; want a failure saying scanned no *_test.go files", findings, err)
	}
}

func TestScanFlagsExecutableModeLiteralsInAnyBase(t *testing.T) {
	for _, mode := range []string{"0o755", "0755", "0x1ed", "0o700", "0o711", "(0o644 | 0o100)", "0o7_55"} {
		found, err := wfsScanSource("a_test.go", wfsSnippet("\tos.WriteFile(\"p\", nil, "+mode+")"))
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || found[0].Loc != "a_test.go:6" || !strings.Contains(found[0].Reason, "execute bits") {
			t.Errorf("mode %s: findings %v, want one executable finding at a_test.go:6", mode, found)
		}
	}
}

func TestScanFlagsOpenFileSplitOverLines(t *testing.T) {
	src := wfsSnippet("\tos.OpenFile(\"p\",\n\t\tos.O_CREATE|os.O_WRONLY,\n\t\t0o755)")
	found, err := wfsScanSource("b_test.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Call != "os.OpenFile" || found[0].Loc != "b_test.go:6" {
		t.Fatalf("findings %v, want one os.OpenFile finding at b_test.go:6", found)
	}
	msg := found[0].String()
	for _, want := range []string{"b_test.go:6", "os.OpenFile", "testenv.WriteExecutable", "testenv.CopyExecutable"} {
		if !strings.Contains(msg, want) {
			t.Errorf("finding %q does not mention %s", msg, want)
		}
	}
}

func TestScanAllowsNonExecutableModes(t *testing.T) {
	src := wfsSnippet("\tos.WriteFile(\"p\", nil, 0o644)\n\tos.OpenFile(\"p\", os.O_RDONLY, 0)\n\tos.WriteFile(\"p\", nil, 0600)")
	found, err := wfsScanSource("c_test.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 0 {
		t.Fatalf("findings %v, want none for non-executable modes", found)
	}
}

func TestScanReportsVariableModeAsUndecidable(t *testing.T) {
	for _, mode := range []string{"mode", "os.ModePerm", "0o644 + 0o111", "mode | 0o644"} {
		found, err := wfsScanSource("d_test.go", wfsSnippet("\tos.WriteFile(\"p\", nil, "+mode+")"))
		if err != nil {
			t.Fatal(err)
		}
		if len(found) != 1 || !strings.Contains(found[0].Reason, "undecidable") {
			t.Errorf("mode %s: findings %v, want one undecidable finding", mode, found)
		}
	}
}

func TestScanFollowsRenamedOsImport(t *testing.T) {
	src := []byte("package x\n\nimport osx \"os\"\n\nfunc f() {\n\tosx.WriteFile(\"p\", nil, 0o755)\n}\n")
	found, err := wfsScanSource("e_test.go", src)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Loc != "e_test.go:6" {
		t.Fatalf("findings %v, want one finding at e_test.go:6", found)
	}
}

func TestScanSkipsAllowListedCalls(t *testing.T) {
	found, err := wfsScanSource("f_test.go", wfsSnippet("\tos.WriteFile(\"p\", nil, 0o755)\n\tos.WriteFile(\"q\", nil, 0o755)"))
	if err != nil {
		t.Fatal(err)
	}
	kept, stale := wfsApplyAllowList(found, []wfsAllowEntry{{Loc: "f_test.go:6", Reason: "needed"}})
	if len(stale) != 0 {
		t.Fatalf("stale entries %v, want none", stale)
	}
	if len(kept) != 1 || kept[0].Loc != "f_test.go:7" {
		t.Fatalf("kept %v, want only the call at f_test.go:7", kept)
	}
}

func TestScanReportsStaleAllowListEntries(t *testing.T) {
	found, err := wfsScanSource("g_test.go", wfsSnippet("\tos.WriteFile(\"p\", nil, 0o644)"))
	if err != nil {
		t.Fatal(err)
	}
	entry := wfsAllowEntry{Loc: "g_test.go:6", Reason: "no longer needed"}
	kept, stale := wfsApplyAllowList(found, []wfsAllowEntry{entry})
	if len(kept) != 0 {
		t.Fatalf("kept %v, want none", kept)
	}
	if len(stale) != 1 || stale[0] != entry {
		t.Fatalf("stale %v, want %v", stale, entry)
	}
}
