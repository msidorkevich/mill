package plan

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// testTree writes files (path to content) into a temporary directory and returns it.
func testTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func testSource(names ...string) string {
	src := "package x\n\nimport \"testing\"\n"
	for _, n := range names {
		src += "\nfunc " + n + "(t *testing.T) {}\n"
	}
	return src
}

func selectedPlan(check string, owns ...string) Plan {
	s := task("a")
	s.Checks = []string{check}
	s.Owns = owns
	return mk(s)
}

func TestSelectedTestOwnerWarnsAboutTestOutsideOwns(t *testing.T) {
	t.Parallel()
	root := testTree(t, map[string]string{"internal/foo/x_test.go": testSource("TestX")})
	check := "go test -run TestX ./internal/foo/"
	vs := selectedPlan(check, "internal/foo/y_test.go").SelectedTestOwnerWarningValues(Toolchain{Root: root})
	want := `task "a": check "go test -run TestX ./internal/foo/" runs TestX, defined in internal/foo/x_test.go, which the task does not own: add the file to its owns or narrow the check`
	if len(vs) != 1 || vs[0].Kind != SelectedTestOwner || !slices.Equal(vs[0].Tasks, []string{"a"}) || vs[0].Text != want {
		t.Fatalf("values = %+v, want one selected-test-owner warning %q", vs, want)
	}
}

func TestSelectedTestOwnerNoWarning(t *testing.T) {
	t.Parallel()
	root := testTree(t, map[string]string{"internal/foo/x_test.go": testSource("TestX")})
	for name, c := range map[string]struct {
		check, owns, root string
	}{
		"owned by path":       {"go test -run TestX ./internal/foo", "internal/foo/x_test.go", root},
		"owned by glob":       {"go test -run TestX ./internal/foo", "internal/**", root},
		"nothing matches":     {"go test -run TestNone ./internal/foo", "", root},
		"no such package":     {"go test -run TestX ./internal/new/ ./other/...", "", root},
		"no root":             {"go test -run TestX ./internal/foo", "", ""},
		"no run pattern":      {"go test ./internal/foo", "", root},
		"empty run pattern":   {"go test -run= ./internal/foo", "", root},
		"no relative package": {"go test -run TestX github.com/x/internal/foo", "", root},
		"not go test":         {"echo go test -run TestX ./internal/foo", "", root},
		"quoted separator":    {"echo '; go test -run TestX ./internal/foo'", "", root},
		"after -args":         {"go test -run TestX -args ./internal/foo", "", root},
		"flag value":          {"go test -run TestX -coverpkg ./internal/foo ./new", "", root},
	} {
		p := selectedPlan(c.check, c.owns)
		if got := p.SelectedTestOwnerWarnings(Toolchain{Root: c.root}); len(got) != 0 {
			t.Errorf("%s: warnings = %q, want none", name, got)
		}
	}
}

func TestSelectedTestOwnerSelectsTestsAsGoTestDoes(t *testing.T) {
	t.Parallel()
	root := testTree(t, map[string]string{
		"root_test.go":           testSource("TestRoot"),
		"a/a_test.go":            "//go:build e2e\n\n" + testSource("TestBeta", "TestAlpha", "Testlower"),
		"a/main_test.go":         "package x\n\nimport \"testing\"\n\nfunc TestMain(m *testing.M) {}\n",
		"a/deep/d_test.go":       testSource("TestDeep"),
		"a/testdata/t_test.go":   testSource("TestData"),
		"a/vendor/v_test.go":     testSource("TestVendor"),
		"a/.hidden/h_test.go":    testSource("TestHidden"),
		"a/_skipped/s_test.go":   testSource("TestSkipped"),
		"a/module/go.mod":        "module m\n",
		"a/module/m_test.go":     testSource("TestModule"),
		"b/b_test.go":            testSource("TestGamma"),
		"b/not_a_test_helper.go": testSource("TestHelper"),
	})
	const a, deep, b = "a/a_test.go", "a/deep/d_test.go", "b/b_test.go"
	for check, want := range map[string][]string{
		"go test -run . ./a":                                    {"TestAlpha, TestBeta in " + a},
		"go test -run Alph ./a/":                                {"TestAlpha in " + a},
		"go test -run '^Alpha' ./a":                             nil,
		"go test -run '^TestAlpha$|^TestBeta$' ./a":             {"TestAlpha, TestBeta in " + a},
		`go test -run "Test(Alpha|Gamma)$" ./a ./b`:             {"TestAlpha in " + a, "TestGamma in " + b},
		"go test -run=TestBeta ./a":                             {"TestBeta in " + a},
		"go test --run TestBeta ./a":                            {"TestBeta in " + a},
		"go test --run=TestBeta ./a":                            {"TestBeta in " + a},
		"go test -run 'TestAlpha/some case' ./a":                {"TestAlpha in " + a},
		"go test -run 'TestAlpha/x|TestBeta' ./a":               {"TestAlpha, TestBeta in " + a},
		"go test -run 'TestAlpha[/]x' ./a":                      nil,
		"go test -run Test ./a/...":                             {"TestAlpha, TestBeta in " + a, "TestDeep in " + deep},
		"go test -run TestRoot .":                               {"TestRoot in root_test.go"},
		"go test -run 'TestDeep|TestGamma' ./...":               {"TestDeep in " + deep, "TestGamma in " + b},
		"CGO_ENABLED=0 X='a b' go test -count 1 -run Gamma ./b": {"TestGamma in " + b},
		"go vet ./a && go test -run Alpha ./a; true":            {"TestAlpha in " + a},
		"false || go test ./b -run Gamma 2>&1 | tee log":        {"TestGamma in " + b},
		"go test -run Alpha ./a > ./b/b_test.go":                {"TestAlpha in " + a},
	} {
		var got []string
		for _, w := range selectedPlan(check).SelectedTestOwnerWarnings(Toolchain{Root: root}) {
			_, rest, _ := strings.Cut(w, " runs ")
			rest, _, _ = strings.Cut(rest, ", which the task")
			got = append(got, strings.Replace(rest, ", defined in ", " in ", 1))
		}
		if !slices.Equal(got, want) {
			t.Errorf("check %q: selected %q, want %q", check, got, want)
		}
	}
}

func TestSelectedTestOwnerSaysWhenItCannotDecide(t *testing.T) {
	t.Parallel()
	root := testTree(t, map[string]string{
		"a/a_test.go":      testSource("TestA"),
		"broken/b_test.go": "package x\nfunc {",
		"file":             "",
	})
	// A symlink to a directory, named like a test file, cannot be read as one.
	if err := os.Mkdir(filepath.Join(root, "unreadable"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "a"), filepath.Join(root, "unreadable", "u_test.go")); err != nil {
		t.Fatal(err)
	}
	for check, why := range map[string]string{
		"go test -run 'Test(' ./a":        "invalid -run pattern",
		"go test -run 'TestA/[' ./a":      "invalid -run pattern",
		"go test -run TestA ./broken":     "cannot read test file broken/b_test.go",
		"go test -run TestA ./unreadable": "cannot read test file unreadable/u_test.go",
		"go test -run TestA ./file":       "cannot read directory file",
		"go test -run 'TestA ./a":         "unterminated",
	} {
		got := selectedPlan(check, "**").SelectedTestOwnerWarnings(Toolchain{Root: root})
		if len(got) != 1 || !strings.Contains(got[0], "could not be decided: ") || !strings.Contains(got[0], why) {
			t.Errorf("check %q: warnings = %q, want one saying it could not be decided: %s", check, got, why)
		}
	}
}

func TestSelectedTestOwnerWarningComesBeforeDeepChain(t *testing.T) {
	t.Parallel()
	root := testTree(t, map[string]string{"a/a_test.go": testSource("TestA")})
	p := selectedPlan("go test -run TestA ./a")
	for i, id := range []string{"b", "c", "d"} {
		s := task(id, p.Tasks[i].ID)
		s.Owns = []string{id + "/**"}
		p.Tasks = append(p.Tasks, s)
	}
	tc := Toolchain{Root: root}
	var kinds []WarningKind
	for _, w := range p.WarningValuesFor("make check", tc) {
		kinds = append(kinds, w.Kind)
	}
	if want := []WarningKind{SelectedTestOwner, DeepChain}; !slices.Equal(kinds, want) {
		t.Errorf("kinds = %q, want %q", kinds, want)
	}
	if got := p.WarningsFor("make check", tc); len(got) != 2 || !strings.Contains(got[0], "runs TestA") {
		t.Errorf("WarningsFor = %q, want the selected test warning first of two", got)
	}
}
