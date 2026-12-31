package gate

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
)

// gradleE2EJUnitVersion is the JUnit Jupiter version the demo build asks for. The offline build
// needs it in the Gradle cache, so the lookup below uses the same constant.
const gradleE2EJUnitVersion = "5.10.2"

const gradleE2EBuild = `plugins { id 'java' }
repositories { mavenCentral() }
dependencies {
    testImplementation 'org.junit.jupiter:junit-jupiter:` + gradleE2EJUnitVersion + `'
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

// gradleE2EUserHome returns the Gradle user home the gradle process gets from env: the
// GRADLE_USER_HOME entry when env has one, otherwise .gradle under the HOME entry.
func gradleE2EUserHome(env []string) (string, error) {
	if h, ok := gradleE2EEnvValue(env, "GRADLE_USER_HOME"); ok {
		return h, nil
	}
	home, ok := gradleE2EEnvValue(env, "HOME")
	if !ok {
		return "", errors.New("neither GRADLE_USER_HOME nor HOME is in the worker environment")
	}
	return filepath.Join(home, ".gradle"), nil
}

// gradleE2EEnvValue returns the value of key in env, a list of "KEY=value" entries.
func gradleE2EEnvValue(env []string, key string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, key+"="); ok {
			return v, true
		}
	}
	return "", false
}

// gradleE2EJUnitDir returns the cache directory of the JUnit Jupiter jars under gradleHome.
func gradleE2EJUnitDir(gradleHome string) string {
	return filepath.Join(gradleHome, "caches", "modules-2", "files-2.1", "org.junit.jupiter",
		"junit-jupiter", gradleE2EJUnitVersion)
}

// gradleE2EJUnitCached reports whether the JUnit cache directory under gradleHome holds at least
// one file, and returns the directory it looked at. A missing directory is not cached; any other
// error means the lookup cannot decide, so it is returned.
func gradleE2EJUnitCached(gradleHome string) (string, bool, error) {
	dir := gradleE2EJUnitDir(gradleHome)
	if _, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return dir, false, nil
		}
		return dir, false, err
	}
	found := false
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return dir, found, err
}

func TestGradleE2ECachedJUnitMissingDirIsNotFound(t *testing.T) {
	dir, found, err := gradleE2EJUnitCached(t.TempDir())
	if err != nil || found {
		t.Fatalf("lookup = %v, %v; want not found without error", found, err)
	}
	if !strings.HasSuffix(dir, filepath.Join("junit-jupiter", "5.10.2")) {
		t.Errorf("looked at %s, want the JUnit 5.10.2 cache directory", dir)
	}
}

func TestGradleE2ECachedJUnitEmptyDirIsNotFound(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(gradleE2EJUnitDir(home), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, found, err := gradleE2EJUnitCached(home); err != nil || found {
		t.Fatalf("lookup = %v, %v; want an empty directory not to count as cached", found, err)
	}
}

func TestGradleE2ECachedJUnitDirWithFileIsFound(t *testing.T) {
	home := t.TempDir()
	// Gradle stores each jar under a hash directory, so the file sits one level down.
	jarDir := filepath.Join(gradleE2EJUnitDir(home), "0123abcd")
	if err := os.MkdirAll(jarDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jarDir, "junit-jupiter-5.10.2.jar"), []byte("jar"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, found, err := gradleE2EJUnitCached(home); err != nil || !found {
		t.Fatalf("lookup = %v, %v; want the cached jar to be found", found, err)
	}
}

func TestGradleE2EUserHomeComesFromWorkerEnv(t *testing.T) {
	if got, err := gradleE2EUserHome([]string{"PATH=/bin", "HOME=/home/u"}); err != nil || got != "/home/u/.gradle" {
		t.Fatalf("user home without GRADLE_USER_HOME = %q, %v; want /home/u/.gradle", got, err)
	}
	if got, err := gradleE2EUserHome([]string{"HOME=/home/u", "GRADLE_USER_HOME=/opt/gh"}); err != nil || got != "/opt/gh" {
		t.Fatalf("user home with GRADLE_USER_HOME = %q, %v; want /opt/gh", got, err)
	}
}

func TestGradleE2EFailedJUnitTestIsFoundInTheReport(t *testing.T) {
	if os.Getenv("MILL_GRADLE_E2E") != "1" {
		t.Skip("set MILL_GRADLE_E2E=1 to run the Gradle end-to-end test")
	}
	home, err := gradleE2EUserHome(host.WorkerEnv())
	if err != nil {
		t.Fatalf("cannot find the Gradle user home: %v", err)
	}
	if dir, found, err := gradleE2EJUnitCached(home); err != nil {
		t.Fatalf("looking for the cached JUnit %s in %s: %v", gradleE2EJUnitVersion, dir, err)
	} else if !found {
		t.Skipf("skipping: JUnit %s is not cached; looked in %s (run a build online once to fill it)", gradleE2EJUnitVersion, dir)
	}
	dir := gradleE2EProject(t)
	gradleE2ESkipUnlessWorks(t, dir)

	o := opts(t, "gradle check --offline")
	o.Dir = dir
	o.Env = host.WorkerEnv()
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
