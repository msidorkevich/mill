package repotest

import (
	"io/fs"
	"path"
	"strings"
	"testing"
)

// contractTestNames returns the test names of a contract test regex, the form ^Name$ or
// ^(Name|Name)$. ok is false for any other regex.
func contractTestNames(re string) (names []string, ok bool) {
	body, ok := strings.CutPrefix(re, "^")
	if !ok {
		return nil, false
	}
	if body, ok = strings.CutSuffix(body, "$"); !ok {
		return nil, false
	}
	body = strings.TrimSuffix(strings.TrimPrefix(body, "("), ")")
	names = strings.Split(body, "|")
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, `()|*+?.[]{}\^$`) {
			return nil, false
		}
	}
	return names, true
}

// TestContractListNamesTestsThatExistInTheirPackages reads scripts/contract-tests.txt and checks
// that every line is a package and a regex of test names, and that each named test is declared in
// that package. go test -run exits 0 when nothing matches, so a misspelt name would pass silently.
func TestContractListNamesTestsThatExistInTheirPackages(t *testing.T) {
	lines := strings.Split(strings.TrimSpace(string(repoFile(t, "scripts/contract-tests.txt"))), "\n")
	if len(lines) == 0 || lines[0] == "" {
		t.Fatal("scripts/contract-tests.txt lists no contract tests")
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			t.Errorf("scripts/contract-tests.txt line %q: want <package> <test regex>", line)
			continue
		}
		pkg, re := fields[0], fields[1]
		dir, ok := strings.CutPrefix(pkg, "./")
		if !ok {
			t.Errorf("scripts/contract-tests.txt line %q: the package %q is not a ./ path", line, pkg)
			continue
		}
		names, ok := contractTestNames(re)
		if !ok {
			t.Errorf("scripts/contract-tests.txt line %q: the regex %q is not ^Name$ or ^(Name|Name)$", line, re)
			continue
		}
		entries, err := fs.ReadDir(repoFS, dir)
		if err != nil {
			t.Errorf("scripts/contract-tests.txt line %q: package directory %s: %v", line, dir, err)
			continue
		}
		var src strings.Builder
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), "_test.go") {
				src.Write(repoFile(t, path.Join(dir, e.Name())))
			}
		}
		for _, name := range names {
			if !strings.Contains(src.String(), "func "+name+"(t *testing.T)") {
				t.Errorf("scripts/contract-tests.txt line %q: %s declares no test %s", line, dir, name)
			}
		}
	}
}
