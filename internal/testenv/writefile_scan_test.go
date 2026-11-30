package testenv

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// writeFileCall matches an os.WriteFile call on one line whose mode argument is a literal octal
// number, optionally wrapped in fs.FileMode or os.FileMode. The scan reads every *_test.go file,
// this one included, so the sample lines in the matcher test spell the call by concatenation.
var writeFileCall = regexp.MustCompile(`os\.WriteFile\(.*,\s*(?:(?:fs|os)\.FileMode\(\s*)?(0[oO]?[0-7]+)\s*\)?\s*\)`)

// executableWriteFileCall reports whether line calls os.WriteFile with a literal mode that has
// any execute bit set. A mode that cannot be parsed counts as executable, so the scan fails
// rather than passing a file it could not decide.
func executableWriteFileCall(line string) bool {
	m := writeFileCall.FindStringSubmatch(line)
	if m == nil {
		return false
	}
	mode, err := strconv.ParseUint(m[1], 0, 32)
	if err != nil {
		return true
	}
	return fs.FileMode(mode)&0o111 != 0
}

// findRepoRoot returns the nearest directory at or above dir that holds a go.mod file.
func findRepoRoot(dir string) (string, error) {
	for {
		_, err := os.Stat(filepath.Join(dir, "go.mod"))
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no go.mod found above %s", dir)
		}
		dir = parent
	}
}

// executableWriteFileViolations returns "file:line: text" for each line of each *_test.go file
// under root that calls os.WriteFile with an executable mode. Hidden directories are skipped.
func executableWriteFileViolations(root string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(b), "\n") {
			if executableWriteFileCall(line) {
				out = append(out, fmt.Sprintf("%s:%d: %s", rel, i+1, strings.TrimSpace(line)))
			}
		}
		return nil
	})
	return out, err
}

func TestNoTestWritesAnExecutableWithOsWriteFile(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	root, err := findRepoRoot(cwd)
	if err != nil {
		t.Fatal(err)
	}
	violations, err := executableWriteFileViolations(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range violations {
		t.Errorf("%s: test writes an executable with os.WriteFile; use testenv.WriteExecutable", v)
	}
}

func TestWriteFileModeMatcherFlagsOnlyExecutableLiteralModes(t *testing.T) {
	const call = "os" + ".WriteFile("
	tests := []struct {
		line string
		want bool
	}{
		{call + "p, b, 0o755); err != nil {", true},
		{call + "p, b, 0755)", true},
		{call + "p, b, 0o700)", true},
		{call + "p, b, 0o500)", true},
		{call + "p, b, 0o744)", true},
		{call + "p, b, fs.FileMode(0o711))", true},
		{call + "p, b, os.FileMode(0o751))", true},
		{call + "p, []byte(s), 0o755); err != nil {", true},
		{call + "p, b, 0o644); err != nil {", false},
		{call + "p, b, 0o600)", false},
		{call + "p, b, fs.FileMode(0o640))", false},
		{call + "p, b, mode)", false},
		{"\tif err := os.ReadFile(p); err != nil {", false},
		{"// the file is 0o755 once written", false},
	}
	for _, tc := range tests {
		if got := executableWriteFileCall(tc.line); got != tc.want {
			t.Errorf("executableWriteFileCall(%q) = %v, want %v", tc.line, got, tc.want)
		}
	}
}

func TestWriteFileViolationsNameTheFileAndLine(t *testing.T) {
	const call = "os" + ".WriteFile("
	root := t.TempDir()
	body := "package x\n\nfunc f() {\n\t" + call + "p, b, 0o755)\n}\n"
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "a_test.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	// Not a test file, so the same line must not be reported.
	if err := os.WriteFile(filepath.Join(root, "b.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := executableWriteFileViolations(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join("sub", "a_test.go") + ":4: " + call + "p, b, 0o755)"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("violations = %q, want %q", got, want)
	}
}
