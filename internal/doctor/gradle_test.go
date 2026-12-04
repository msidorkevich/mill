package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gradleRepo is an initialized repository whose .gitignore is gitignore ("" writes none)
// and whose root has a fake gradlew running script ("" means no gradlew).
func gradleRepo(t *testing.T, gitignore, script string) string {
	t.Helper()
	dir := gitRepo(t)
	p := initRepo(t, dir, `check_cmd = "./gradlew test"`)
	if gitignore != "" {
		if err := os.WriteFile(filepath.Join(p.Root, ".gitignore"), []byte(gitignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if script != "" {
		testenv.WriteExecutable(t, filepath.Join(p.Root, "gradlew"), []byte("#!/bin/sh\n"+script+"\n"))
	}
	return dir
}

const gradleVersionScript = `[ "$1" = --version ] || exit 3
echo
echo "------------------------------------------------------------"
echo "Gradle 9.9.3"
echo "------------------------------------------------------------"
echo
echo "Kotlin:        2.2.0"`

func runGradleDoctor(dir string, timeout time.Duration) Report {
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.GradleTimeout = timeout
	return Run(context.Background(), o)
}

func TestGradleCheckShowsWrapperVersion(t *testing.T) {
	t.Parallel()
	r := runGradleDoctor(gradleRepo(t, "build/\n.gradle/\n", gradleVersionScript), 0)
	c, ok := byName(r)["gradle"]
	if !ok {
		t.Fatalf("no gradle check: %+v", r.Checks)
	}
	if c.Status != OK || c.Detail != "Gradle 9.9.3" {
		t.Fatalf("gradle = %s (%s), want ok (Gradle 9.9.3)", c.Status, c.Detail)
	}
	if !r.OK {
		t.Fatalf("report not OK: %+v", r.Checks)
	}
}

func TestGradleCheckFailsWhenWrapperExitsNonZero(t *testing.T) {
	t.Parallel()
	r := runGradleDoctor(gradleRepo(t, "build/\n.gradle/\n", "echo 'ERROR: JAVA_HOME is set to an invalid directory' >&2; exit 1"), 0)
	c := byName(r)["gradle"]
	if c.Status != Fail {
		t.Fatalf("gradle = %s (%s), want fail", c.Status, c.Detail)
	}
	for _, want := range []string{"./gradlew --version", "JAVA_HOME is set to an invalid directory", "check that JAVA_HOME"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("detail %q lacks %q", c.Detail, want)
		}
	}
	if r.OK {
		t.Fatal("report OK with a failing gradlew")
	}
}

func TestGradleCheckFailsWhenWrapperTimesOut(t *testing.T) {
	t.Parallel()
	r := runGradleDoctor(gradleRepo(t, "build/\n.gradle/\n", "exec sleep 30"), 200*time.Millisecond)
	c := byName(r)["gradle"]
	if c.Status != Fail || !strings.Contains(c.Detail, "timed out") {
		t.Fatalf("gradle = %s (%s), want fail naming the timeout", c.Status, c.Detail)
	}
}

func TestGradleCheckAbsentWithoutGradlew(t *testing.T) {
	t.Parallel()
	r := runGradleDoctor(gradleRepo(t, "", ""), 0)
	if c, ok := byName(r)["gradle"]; ok {
		t.Fatalf("gradle check in a repo without gradlew or Gradle files: %+v", c)
	}
	if !r.OK {
		t.Fatalf("report not OK: %+v", r.Checks)
	}
}

func TestGradleProjectWarnsForEachUnignoredBuildDir(t *testing.T) {
	t.Parallel()
	tests := []struct {
		gitignore string
		missing   []string
		present   []string
	}{
		{"", []string{"build/", ".gradle/"}, nil},
		{"build/\n", []string{".gradle/"}, []string{"build/,"}},
		{".gradle\n", []string{"build/"}, []string{".gradle/"}},
	}
	for _, tt := range tests {
		r := runGradleDoctor(gradleRepo(t, tt.gitignore, gradleVersionScript), 0)
		c := byName(r)["gradle"]
		if c.Status != Warn {
			t.Errorf(".gitignore %q: gradle = %s (%s), want warn", tt.gitignore, c.Status, c.Detail)
			continue
		}
		want := "git does not ignore " + strings.Join(tt.missing, ", ") + ": add them to .gitignore"
		if !strings.Contains(c.Detail, want) || !strings.Contains(c.Detail, "Gradle 9.9.3") {
			t.Errorf(".gitignore %q: detail %q, want it to contain %q and the version", tt.gitignore, c.Detail, want)
		}
		if !r.OK {
			t.Errorf(".gitignore %q: a warning failed the report: %+v", tt.gitignore, r.Checks)
		}
	}
}

func TestGradleProjectWithoutWrapperChecksIgnores(t *testing.T) {
	t.Parallel()
	dir := gradleRepo(t, "", "")
	if err := os.WriteFile(filepath.Join(dir, "settings.gradle.kts"), []byte("rootProject.name = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := byName(runGradleDoctor(dir, 0))["gradle"]
	if c.Status != Warn || !strings.Contains(c.Detail, "git does not ignore build/, .gradle/") {
		t.Fatalf("gradle = %s (%s), want warn naming build/ and .gradle/", c.Status, c.Detail)
	}

	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("/build\n/.gradle\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c = byName(runGradleDoctor(dir, 0))["gradle"]
	if c.Status != OK || strings.Contains(c.Detail, "does not ignore") {
		t.Fatalf("gradle = %s (%s), want ok without a warning", c.Status, c.Detail)
	}
}
