package gate

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
)

const gradleE2EBuild = `plugins { id 'java' }
repositories { mavenCentral() }
dependencies {
    testImplementation 'org.junit.jupiter:junit-jupiter:5.10.2'
    testRuntimeOnly 'org.junit.platform:junit-platform-launcher'
}
test { useJUnitPlatform() }
`

const gradleE2ETest = `package demo;

import static org.junit.jupiter.api.Assertions.assertEquals;

import org.junit.jupiter.api.Test;

class CalcTest {
    @Test
    void addsTwoNumbers() {
        assertEquals(5, 2 + 2);
    }
}
`

const gradleE2EGlob = "**/build/test-results/**/TEST-*.xml"

// gradleE2EProject writes a one-module Gradle project with one failing JUnit 5 test.
func gradleE2EProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{
		"settings.gradle": "rootProject.name = 'demo'\n",
		"build.gradle":    gradleE2EBuild,
		filepath.Join("src", "test", "java", "demo", "CalcTest.java"): gradleE2ETest,
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// gradleE2EReports returns the Gradle test result files under dir.
func gradleE2EReports(dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "build", "test-results", "test", "TEST-*.xml"))
	return m
}

// gradleE2ESkipUnlessWorks skips the test unless java and gradle exist and an offline
// build of the project in dir produces a test report. It runs without the network.
func gradleE2ESkipUnlessWorks(t *testing.T, dir string) {
	t.Helper()
	if _, err := exec.LookPath("java"); err != nil {
		if jh := os.Getenv("JAVA_HOME"); jh == "" {
			t.Skip("skipping: java is not on PATH and JAVA_HOME is not set")
		} else if _, err := os.Stat(filepath.Join(jh, "bin", "java")); err != nil {
			t.Skipf("skipping: JAVA_HOME %s has no bin/java", jh)
		}
	}
	if _, err := exec.LookPath("gradle"); err != nil {
		t.Skip("skipping: gradle is not on PATH")
	}
	cmd := exec.Command("gradle", "check", "--offline", "--no-daemon")
	cmd.Dir = dir
	cmd.Env = host.WorkerEnv()
	out, err := cmd.CombinedOutput()
	if len(gradleE2EReports(dir)) == 0 {
		tail := string(out)
		if len(tail) > 500 {
			tail = tail[len(tail)-500:]
		}
		t.Skipf("skipping: gradle --offline cannot build the demo project here (%v): %s", err, tail)
	}
	if err := os.RemoveAll(filepath.Join(dir, "build")); err != nil {
		t.Fatal(err)
	}
}

func TestGradleE2EFailedJUnitTestIsFoundInTheReport(t *testing.T) {
	dir := gradleE2EProject(t)
	gradleE2ESkipUnlessWorks(t, dir)

	o := opts(t, "gradle check --offline")
	o.Dir = dir
	o.Env = host.WorkerEnv()
	o.Timeout = 5 * time.Minute
	o.TestReports = []string{gradleE2EGlob}
	o.ReapGrace, o.ReapPoll = 50*time.Millisecond, 5*time.Millisecond
	r := Run(context.Background(), o)
	if r.Passed || len(r.Commands) != 1 {
		t.Fatalf("result = %+v, want the failing test to fail the gate", r)
	}
	c := r.Commands[0]
	if c.Tests == nil {
		t.Fatalf("Tests is nil, want the Gradle report (log %s)", c.LogPath)
	}
	want := []string{"demo.CalcTest.addsTwoNumbers"}
	if got := c.Tests.FailedKeys(); !slices.Equal(got, want) {
		t.Fatalf("failed keys = %q, want %q", got, want)
	}
	failed, ok, err := FailedTests(c)
	if err != nil || !ok || !slices.Equal(failed, want) {
		t.Fatalf("FailedTests = %q, %v, %v; want %q", failed, ok, err, want)
	}
	if out, _ := c.Tests.Output(want[0]); !strings.Contains(out, "expected: <5> but was: <4>") {
		t.Errorf("output = %q, want the assertion message", out)
	}
}
