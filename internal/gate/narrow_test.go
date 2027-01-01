package gate

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/profile"
)

// narrowProfileRule returns the rerun rule of the named profile, loaded through config.Load.
func narrowProfileRule(t *testing.T, name string) *config.RerunRule {
	t.Helper()
	text, err := profile.Text(name)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Rerun == nil {
		t.Fatalf("profile %s has no rerun rule", name)
	}
	return cfg.Rerun
}

func TestNarrowCommandBuildsTheRerun(t *testing.T) {
	t.Parallel()
	goRule := narrowProfileRule(t, "go")
	gradleRule := narrowProfileRule(t, "gradle")
	for _, tc := range []struct {
		name   string
		rule   *config.RerunRule
		cmd    string
		failed []TestCase
		want   string
	}{
		{
			name: "go packages from a go test -json report",
			rule: goRule,
			cmd:  "make check",
			failed: []TestCase{
				{Package: "example.com/b", Name: "TestB/sub", File: "go.json"},
				{Package: "example.com/a", Name: "TestA", File: "go.json"},
				{Package: "example.com/b", Name: "TestB", File: "go.json"},
			},
			want: `go test -v -run '^(TestA|TestB)$' example.com/a example.com/b`,
		},
		{
			name:   "match args when the packages are unknown",
			rule:   goRule,
			cmd:    "go test -count=1 ./...",
			failed: []TestCase{{Name: "TestA"}, {Name: "TestB"}},
			want:   `go test -v -run '^(TestA|TestB)$' -count=1 ./...`,
		},
		{
			name: "gradle module from the report path",
			rule: gradleRule,
			cmd:  "./gradlew check",
			failed: []TestCase{{Package: "com.x.FooTest", Name: "com.x.FooTest.bar",
				File: "app/build/test-results/test/TEST-com.x.FooTest.xml"}},
			want: `./gradlew :app:test --tests 'com.x.FooTest.bar'`,
		},
		{
			name: "nested gradle modules and the root project",
			rule: gradleRule,
			cmd:  "make check",
			failed: []TestCase{
				{Package: "com.x.A", Name: "com.x.A.a", File: "libs/core/build/test-results/test/TEST-com.x.A.xml"},
				{Package: "com.x.R", Name: "com.x.R.r", File: "build/test-results/test/TEST-com.x.R.xml"},
				{Package: "com.x.A", Name: "com.x.A.b", File: "libs/core/build/test-results/test/TEST-com.x.A.xml"},
			},
			want: `./gradlew test :libs:core:test --tests 'com.x.A.a' --tests 'com.x.A.b' --tests 'com.x.R.r'`,
		},
		{
			name:   "gradle match args when the report path names no module",
			rule:   gradleRule,
			cmd:    "./gradlew :app:test",
			failed: []TestCase{{Package: "com.x.FooTest", Name: "com.x.FooTest.bar", File: "TEST-com.x.FooTest.xml"}},
			want:   `./gradlew :app:test --tests 'com.x.FooTest.bar'`,
		},
	} {
		got, ok := NarrowCommand(tc.rule, tc.cmd, tc.failed)
		if !ok || got != tc.want {
			t.Errorf("%s: NarrowCommand = %q, %v; want %q, true", tc.name, got, ok, tc.want)
		}
	}
}

func TestNarrowCommandRunsWholeWhenItCannotNarrow(t *testing.T) {
	t.Parallel()
	goRule := narrowProfileRule(t, "go")
	for _, tc := range []struct {
		name   string
		rule   *config.RerunRule
		cmd    string
		failed []TestCase
	}{
		{"no rule", nil, "go test ./...", []TestCase{{Name: "TestA"}}},
		{"no failed tests", goRule, "go test ./...", nil},
		{"a package failure", goRule, "go test ./...", []TestCase{{Name: "TestA"}, {Package: "example.com/a"}}},
		{"no args: make check without packages", goRule, "make check", []TestCase{{Name: "TestA"}}},
		{"except matches", goRule, "go test -run TestX ./...", []TestCase{{Name: "TestA"}}},
	} {
		if got, ok := NarrowCommand(tc.rule, tc.cmd, tc.failed); ok {
			t.Errorf("%s: NarrowCommand = %q, true; want false", tc.name, got)
		}
	}
}

func TestReadReportsNamesEachTestsFileButNotInJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	junit := `<testsuite><testcase classname="com.x.FooTest" name="bar()"><failure message="boom">boom</failure></testcase></testsuite>`
	if err := os.WriteFile(filepath.Join(dir, "TEST-com.x.FooTest.xml"), []byte(junit), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, notes := ReadReports(dir)
	if rep == nil || len(rep.Failed) != 1 {
		t.Fatalf("report = %+v (notes %v), want one failed test", rep, notes)
	}
	if got := rep.Failed[0].File; got != "TEST-com.x.FooTest.xml" {
		t.Errorf("File = %q, want the report file", got)
	}
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"failed":[{"package":"com.x.FooTest","name":"com.x.FooTest.bar","output":"boom\n"}],"files":["TEST-com.x.FooTest.xml"]}`
	if string(b) != want {
		t.Errorf("JSON = %s, want %s", b, want)
	}
}
