package repotest

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// tcsPlannerFile is the file that declares planner.Options, relative to the repository root.
const tcsPlannerFile = "internal/planner/planner.go"

// tcsGradleField matches a Gradle field declared in planner.Options.
var tcsGradleField = regexp.MustCompile(`(?m)^\s*Gradle\s`)

// TestNoGoCodeRunsGradleStop scans the module's non-test Go code: no string literal may
// hold --stop, so nothing in mill can run `gradle --stop` or `./gradlew --stop`.
func TestNoGoCodeRunsGradleStop(t *testing.T) {
	t.Parallel()
	problems, err := tcsStopScan(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// TestToolchainDetectionOnlyInProfile checks that IsGradle is called only in internal/profile
// and that planner.Options has no Gradle field.
func TestToolchainDetectionOnlyInProfile(t *testing.T) {
	t.Parallel()
	problems, err := tcsGradleScan(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range problems {
		t.Error(p)
	}
}

// tcsStopScan scans the non-test Go files under root, skipping hidden directories and testdata
// below root, and returns a problem for each string literal that holds --stop. It fails when it
// scans no Go file, so a broken walk cannot pass.
func tcsStopScan(root string) ([]string, error) {
	var problems []string
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		scanned++
		ast.Inspect(f, func(n ast.Node) bool {
			lit, ok := n.(*ast.BasicLit)
			if !ok || lit.Kind != token.STRING {
				return true
			}
			if s, err := strconv.Unquote(lit.Value); err == nil && strings.Contains(s, "--stop") {
				problems = append(problems, fmt.Sprintf("%s: string literal %s holds --stop", path, lit.Value))
			}
			return true
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan Go files under %s: %w", root, err)
	}
	if scanned == 0 {
		return nil, fmt.Errorf("found no Go files to scan under %s: the walk is broken, so nothing was checked", root)
	}
	return problems, nil
}

// tcsGradleScan scans the non-test Go files under root, skipping .git and .mill directories. It
// returns a problem for each IsGradle call outside internal/profile and for a Gradle field in
// planner.Options. It fails when it scans no Go file or when the planner file is missing, since
// then the Gradle field check cannot decide.
func tcsGradleScan(root string) ([]string, error) {
	var problems []string
	scanned := 0
	plannerChecked := false
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == ".mill" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		for i, line := range strings.Split(string(src), "\n") {
			trim := strings.TrimSpace(line)
			if !strings.Contains(line, "IsGradle(") {
				continue
			}
			if strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "func IsGradle(") {
				continue // a comment or the definition itself
			}
			if !strings.HasPrefix(rel, "internal/profile/") {
				problems = append(problems, fmt.Sprintf("%s:%d calls IsGradle outside internal/profile: %s", rel, i+1, trim))
			}
		}
		if rel == tcsPlannerFile {
			plannerChecked = true
			text := string(src)
			i := strings.Index(text, "type Options struct {")
			if i < 0 {
				return fmt.Errorf("planner.Options not found in %s", rel)
			}
			j := strings.Index(text[i:], "\n}")
			if j < 0 {
				return fmt.Errorf("end of planner.Options not found in %s", rel)
			}
			if tcsGradleField.MatchString(text[i : i+j]) {
				problems = append(problems, "planner.Options still has a Gradle field")
			}
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan Go files under %s: %w", root, err)
	}
	if scanned == 0 {
		return nil, fmt.Errorf("found no Go files to scan under %s: the walk is broken, so nothing was checked", root)
	}
	if !plannerChecked {
		return nil, fmt.Errorf("%s not found under %s: planner.Options cannot be checked", tcsPlannerFile, root)
	}
	return problems, nil
}

// tcsWriteTree writes content to rel under root, creating directories as needed.
func tcsWriteTree(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tcsCleanPlanner writes a planner.Options without a Gradle field under root.
func tcsCleanPlanner(t *testing.T, root string) {
	t.Helper()
	tcsWriteTree(t, root, tcsPlannerFile, "package planner\n\ntype Options struct {\n\tSize int\n}\n")
}

func TestToolchainScansPassOnCleanTree(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsCleanPlanner(t, root)
	tcsWriteTree(t, root, "internal/profile/profile.go", "package profile\n\nfunc Detect(root string) bool {\n\treturn IsGradle(root)\n}\n")
	tcsWriteTree(t, root, "internal/cli/cli.go", "package cli\n\nvar name = \"gradle\"\n")
	stop, err := tcsStopScan(root)
	if err != nil || len(stop) != 0 {
		t.Fatalf("stop scan: problems %v, error %v; want none", stop, err)
	}
	gradle, err := tcsGradleScan(root)
	if err != nil || len(gradle) != 0 {
		t.Fatalf("gradle scan: problems %v, error %v; want none", gradle, err)
	}
}

func TestToolchainStopScanReportsStopLiteral(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsWriteTree(t, root, "internal/run/run.go", "package run\n\nvar args = []string{\"gradle\", \"--stop\"}\n")
	problems, err := tcsStopScan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "string literal \"--stop\" holds --stop") {
		t.Fatalf("problems %q, want one problem naming the --stop literal", problems)
	}
}

func TestToolchainGradleScanReportsIsGradleOutsideProfile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsCleanPlanner(t, root)
	tcsWriteTree(t, root, "internal/profile/profile.go", "package profile\n\nfunc Detect(root string) bool {\n\treturn IsGradle(root)\n}\n")
	tcsWriteTree(t, root, "internal/cli/cli.go", "package cli\n\nfunc run(root string) bool {\n\treturn project.IsGradle(root)\n}\n")
	problems, err := tcsGradleScan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || !strings.Contains(problems[0], "internal/cli/cli.go:4 calls IsGradle outside internal/profile") {
		t.Fatalf("problems %q, want one problem for the call in internal/cli", problems)
	}
}

func TestToolchainGradleScanReportsGradleFieldInPlannerOptions(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsWriteTree(t, root, tcsPlannerFile, "package planner\n\ntype Options struct {\n\tGradle bool\n\tSize   int\n}\n")
	problems, err := tcsGradleScan(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(problems) != 1 || problems[0] != "planner.Options still has a Gradle field" {
		t.Fatalf("problems %q, want the Gradle field of planner.Options", problems)
	}
}

func TestToolchainScansFailWithoutGoFiles(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsWriteTree(t, root, "README.md", "no code here\n")
	if problems, err := tcsStopScan(root); err == nil || !strings.Contains(err.Error(), "found no Go files") {
		t.Fatalf("stop scan: problems %v, error %v; want a failure saying it found no Go files", problems, err)
	}
	if problems, err := tcsGradleScan(root); err == nil || !strings.Contains(err.Error(), "found no Go files") {
		t.Fatalf("gradle scan: problems %v, error %v; want a failure saying it found no Go files", problems, err)
	}
}

func TestToolchainGradleScanFailsWithoutPlannerFile(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	tcsWriteTree(t, root, "internal/cli/cli.go", "package cli\n")
	problems, err := tcsGradleScan(root)
	if err == nil || !strings.Contains(err.Error(), "planner.Options cannot be checked") {
		t.Fatalf("problems %v, error %v; want a failure saying planner.Options cannot be checked", problems, err)
	}
}
