package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
)

// stackWriteFiles writes files (slash paths relative to dir) with their contents.
func stackWriteFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// stackGoLog writes go test text output to a log file and returns a command result for it.
func stackGoLog(t *testing.T, log string) gate.CmdResult {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gate.log")
	if err := os.WriteFile(p, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	return gate.CmdResult{Cmd: "go test ./...", Exit: 1, LogPath: p}
}

func TestTestFilesLocatesGoTestsFromLogByPackage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stackWriteFiles(t, dir, map[string]string{
		"go.mod":            "module example.com/m\n\ngo 1.22\n",
		"x/x_test.go":       "package x\n\nfunc TestOther(t *testing.T) {}\n",
		"x/y_test.go":       "package x\n\nfunc TestX(t *testing.T) {}\n",
		"z/z_test.go":       "package z\n\nfunc TestX(t *testing.T) {}\n",
		"root_test.go":      "package m\n\nfunc TestRoot(t *testing.T) {}\n",
		"x/notatest.go":     "package x\n\nfunc TestX(t *testing.T) {}\n",
		"x/sub/sub_test.go": "package sub\n\nfunc TestX(t *testing.T) {}\n",
	})
	cmd := stackGoLog(t, "--- FAIL: TestX (0.00s)\n    --- FAIL: TestX/case (0.00s)\nFAIL\nFAIL\texample.com/m/x\t0.01s\n"+
		"--- FAIL: TestRoot (0.00s)\nFAIL\texample.com/m\t0.01s\n")
	got, ok := testFiles(context.Background(), dir, cmd, []string{"TestRoot", "TestX", "TestX/case"})
	if !ok {
		t.Fatal("tests not located")
	}
	want := map[string]string{"TestRoot": "root_test.go", "TestX": "x/y_test.go", "TestX/case": "x/y_test.go"}
	if len(got) != len(want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("files = %v, want %v", got, want)
		}
	}
}

func TestTestFilesLocatesGoTestsFromJSONReport(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stackWriteFiles(t, dir, map[string]string{
		"go.mod":      "module example.com/m\n",
		"z/z_test.go": "package z_test\n\nfunc TestZ(t *testing.T) {}\n",
	})
	cmd := gate.CmdResult{Cmd: "go test -json ./...", Exit: 1, Tests: &gate.TestReport{
		Failed: []gate.TestCase{{Package: "example.com/m/z", Name: "TestZ", File: "go.json"}},
		Files:  []string{"go.json"},
	}}
	got, ok := testFiles(context.Background(), dir, cmd, []string{"TestZ"})
	if !ok || got["TestZ"] != "z/z_test.go" {
		t.Fatalf("files = %v, ok = %v", got, ok)
	}
}

func TestTestFilesLocatesJUnitTestsUnderSrcTest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stackWriteFiles(t, dir, map[string]string{
		"app/src/test/java/com/ex/FooTest.java": "class FooTest {}\n",
		"app/src/main/java/com/ex/FooTest.java": "class FooTest {}\n",
		"lib/src/test/kotlin/com/ex/BarTest.kt": "class BarTest\n",
	})
	cmd := gate.CmdResult{Cmd: "gradle test", Exit: 1, Tests: &gate.TestReport{
		Failed: []gate.TestCase{
			{Package: "com.ex.FooTest", Name: "com.ex.FooTest.works", File: "TEST-a.xml"},
			{Package: "com.ex.BarTest$Inner", Name: "com.ex.BarTest$Inner.nested", File: "TEST-b.xml"},
		},
		Files: []string{"TEST-a.xml", "TEST-b.xml"},
	}}
	got, ok := testFiles(context.Background(), dir, cmd, []string{"com.ex.BarTest$Inner.nested", "com.ex.FooTest.works"})
	if !ok || got["com.ex.FooTest.works"] != "app/src/test/java/com/ex/FooTest.java" || got["com.ex.BarTest$Inner.nested"] != "lib/src/test/kotlin/com/ex/BarTest.kt" {
		t.Fatalf("files = %v, ok = %v", got, ok)
	}
}

func TestTestFilesCannotDecideWhenATestIsNotLocated(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stackWriteFiles(t, dir, map[string]string{
		"go.mod":                            "module example.com/m\n",
		"x/x_test.go":                       "package x\n\nfunc TestX(t *testing.T) {}\n",
		"x/dup_test.go":                     "package x\n\nfunc TestDup(t *testing.T) {}\n",
		"x/dup2_test.go":                    "package x\n\nfunc TestDup(t *testing.T) {}\n",
		"a/src/test/java/com/ex/Twice.java": "class Twice {}\n",
		"b/src/test/java/com/ex/Twice.java": "class Twice {}\n",
	})
	log := "--- FAIL: TestX (0.00s)\n--- FAIL: TestGone (0.00s)\n--- FAIL: TestDup (0.00s)\nFAIL\texample.com/m/x\t0.01s\n" +
		"FAIL\texample.com/m/broken [build failed]\n" +
		"--- FAIL: TestElsewhere (0.00s)\nFAIL\tother.org/pkg\t0.01s\n"
	for _, tc := range []struct {
		name  string
		tests []string
	}{
		{"missing function", []string{"TestX", "TestGone"}},
		{"defined twice", []string{"TestDup"}},
		{"package failure", []string{"pkg:example.com/m/broken"}},
		{"outside the module", []string{"TestElsewhere"}},
		{"not in the output", []string{"TestNever"}},
		{"no tests", nil},
	} {
		if got, ok := testFiles(context.Background(), dir, stackGoLog(t, log), tc.tests); ok {
			t.Errorf("%s: located %v, want ok = false", tc.name, got)
		}
	}
	junit := gate.CmdResult{Cmd: "gradle test", Exit: 1, Tests: &gate.TestReport{
		Failed: []gate.TestCase{{Package: "com.ex.Twice", Name: "com.ex.Twice.t", File: "TEST.xml"}},
		Files:  []string{"TEST.xml"},
	}}
	if got, ok := testFiles(context.Background(), dir, junit, []string{"com.ex.Twice.t"}); ok {
		t.Errorf("JUnit class in two files: located %v, want ok = false", got)
	}
	noMod := t.TempDir()
	stackWriteFiles(t, noMod, map[string]string{"x/x_test.go": "package x\n\nfunc TestX(t *testing.T) {}\n"})
	if got, ok := testFiles(context.Background(), noMod, stackGoLog(t, log), []string{"TestX"}); ok {
		t.Errorf("no go.mod: located %v, want ok = false", got)
	}
}
