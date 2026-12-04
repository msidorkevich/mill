package skiptest

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
)

// goPattern finds Go test skips, as the Go profile does.
var goPattern = config.SkipPattern{
	Files:    []string{"*_test.go"},
	Pattern:  `\b[A-Za-z_][A-Za-z0-9_]*\.(SkipNow|Skipf|Skip)\s*\(`,
	Comments: []string{"//"},
}

// jvmFiles are the Java and Kotlin test sources.
var jvmFiles = []string{"*/src/test/*.java", "src/test/*.java", "*/src/test/*.kt", "src/test/*.kt"}

// jvmDeclarations find Java and Kotlin class and method declarations.
var jvmDeclarations = []string{
	`\b(?:class|interface|object)\s+(?P<class>[A-Za-z_][A-Za-z0-9_]*)`,
	`\bfun\s+(?:<[^>]*>\s*)?(?:[A-Za-z_][A-Za-z0-9_.]*\.)?(?P<method>[A-Za-z_][A-Za-z0-9_]*)\s*\(`,
	`^\s*(?:(?:public|protected|private|static|final|synchronized|abstract|default)\s+)*(?:<[^>]*>\s*)?(?P<type>[A-Za-z_][A-Za-z0-9_<>\[\],.?]*)\s+(?P<method>[A-Za-z_][A-Za-z0-9_]*)\s*\([^;]*$`,
}

var jvmNotMethods = []string{"return", "new", "else", "throw", "case", "assert"}

// jvmPatterns find JUnit skip annotations and assumptions, as the Java/Kotlin profiles do.
var jvmPatterns = []config.SkipPattern{
	{Files: jvmFiles, Pattern: `@(?:Disabled|Ignore)\b`, Comments: []string{"//", "*", "/*"},
		Declarations: jvmDeclarations, NotMethods: jvmNotMethods, NextDeclaration: true},
	{Files: jvmFiles, Pattern: `\b(?:Assumptions|Assume)\s*\.\s*assume[A-Za-z]*\s*\(`, Comments: []string{"//", "*", "/*"},
		Declarations: jvmDeclarations, NotMethods: jvmNotMethods},
}

// allPatterns are the Go and Java/Kotlin patterns together.
var allPatterns = append([]config.SkipPattern{goPattern}, jvmPatterns...)

// repo creates a temporary git repo whose first commit holds files and returns its dir and sha.
func repo(t *testing.T, files map[string]string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	if _, err := gitx.Run(context.Background(), dir, "init", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	return dir, commit(t, dir, files)
}

func commit(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sha, err := gitx.CommitAll(context.Background(), dir, "change")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func added(t *testing.T, dir, start, head string) []Skip {
	t.Helper()
	got, err := Added(context.Background(), dir, start, head, allPatterns)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

const base = "package x\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n}\n"

func TestSkipWithLiteralReportsFileLineAndReason(t *testing.T) {
	dir, start := repo(t, map[string]string{"pkg/a_test.go": base})
	head := commit(t, dir, map[string]string{"pkg/a_test.go": "package x\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"why\")\n}\n"})
	want := []Skip{{File: "pkg/a_test.go", Line: 6, Reason: "why"}}
	if got := added(t, dir, start, head); !reflect.DeepEqual(got, want) {
		t.Fatalf("skips = %+v, want %+v", got, want)
	}
}

func TestSkipfReportsFormatStringAndAnyReceiver(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	head := commit(t, dir, map[string]string{
		"a_test.go": base + "\nfunc TestB(tt *testing.T) {\n\ttt.Skipf(\"flaky on %s\", \"ci\")\n}\n",
		"b_test.go": "package x\n\nimport \"testing\"\n\nfunc BenchmarkC(b *testing.B) {\n\tb.Skip(`raw reason`)\n}\n",
	})
	want := []Skip{
		{File: "a_test.go", Line: 9, Reason: "flaky on %s"},
		{File: "b_test.go", Line: 6, Reason: "raw reason"},
	}
	if got := added(t, dir, start, head); !reflect.DeepEqual(got, want) {
		t.Fatalf("skips = %+v, want %+v", got, want)
	}
}

func TestSkipNowAndNonLiteralSkipReportEmptyReason(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	head := commit(t, dir, map[string]string{"a_test.go": base + "\nfunc TestB(t *testing.T) {\n\tt.SkipNow()\n\tt.Skip(reason)\n}\n"})
	want := []Skip{{File: "a_test.go", Line: 9, Reason: ""}, {File: "a_test.go", Line: 10, Reason: ""}}
	if got := added(t, dir, start, head); !reflect.DeepEqual(got, want) {
		t.Fatalf("skips = %+v, want %+v", got, want)
	}
}

func TestSkipPresentBeforeStartIsNotReported(t *testing.T) {
	old := "package x\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {\n\tt.Skip(\"old\")\n}\n"
	dir, start := repo(t, map[string]string{"a_test.go": old})
	head := commit(t, dir, map[string]string{"a_test.go": "// header\n" + old + "\nfunc TestB(t *testing.T) {}\n"})
	if got := added(t, dir, start, head); len(got) != 0 {
		t.Fatalf("skips = %+v, want none", got)
	}
}

func TestSkipInNonTestFileIsIgnored(t *testing.T) {
	dir, start := repo(t, map[string]string{"a.go": "package x\n"})
	head := commit(t, dir, map[string]string{
		"a.go":      "package x\n\nfunc f(t T) { t.Skip(\"no\") }\n",
		"notes.txt": "t.Skip(\"no\")\n",
	})
	if got := added(t, dir, start, head); len(got) != 0 {
		t.Fatalf("skips = %+v, want none", got)
	}
}

func TestSkipDetectionFailsOnUnknownRevision(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	if _, err := Added(context.Background(), dir, start, "0000000000000000000000000000000000000000", allPatterns); err == nil {
		t.Fatal("Added succeeded on an unknown revision")
	}
}

func TestSkipInCommentIsIgnored(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	head := commit(t, dir, map[string]string{"a_test.go": base + "\n// t.Skip(\"no\")\n\t// t.SkipNow()\n"})
	if got := added(t, dir, start, head); len(got) != 0 {
		t.Fatalf("skips = %+v, want none", got)
	}
}

func TestAddedFindsNothingWithoutSkipPatterns(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	head := commit(t, dir, map[string]string{"a_test.go": base + "\nfunc TestB(t *testing.T) {\n\tt.Skip(\"why\")\n}\n"})
	for _, patterns := range [][]config.SkipPattern{nil, {}} {
		// An unknown directory proves no git command runs.
		got, err := Added(context.Background(), filepath.Join(dir, "missing"), start, head, patterns)
		if err != nil || got != nil {
			t.Fatalf("Added = %+v, %v; want nil, nil", got, err)
		}
	}
}

func TestAddedScansOnlyFilesOfEachPattern(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base, "src/test/java/A.java": "class A {}\n"})
	head := commit(t, dir, map[string]string{
		"a_test.go":            base + "\nfunc TestB(t *testing.T) {\n\tt.Skip(\"go\")\n}\n",
		"src/test/java/A.java": "class A {\n    @Disabled(\"java\")\n    void a() {}\n}\n",
	})
	got, err := Added(context.Background(), dir, start, head, []config.SkipPattern{goPattern})
	if err != nil {
		t.Fatal(err)
	}
	want := []Skip{{File: "a_test.go", Line: 9, Reason: "go"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("skips = %+v, want %+v", got, want)
	}
}

func TestAddedFailsOnPatternThatDoesNotCompile(t *testing.T) {
	dir, start := repo(t, map[string]string{"a_test.go": base})
	bad := []config.SkipPattern{{Files: []string{"*_test.go"}, Pattern: "("}}
	if _, err := Added(context.Background(), dir, start, start, bad); err == nil {
		t.Fatal("Added succeeded with a pattern that does not compile")
	}
}
