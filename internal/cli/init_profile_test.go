package cli

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
)

func writeFiles(t *testing.T, root string, names ...string) {
	t.Helper()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(root, n), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// keyLines counts the uncommented lines of text that set key at the top level.
func keyLines(text, key string) int {
	return len(regexp.MustCompile(`(?m)^`+regexp.QuoteMeta(key)+`\s*=`).FindAllString(text, -1))
}

// initProfile runs mill init in a temporary repo holding files and returns the result, the
// written config text and the loaded config.
func initProfile(t *testing.T, files ...string) (result, string, config.Config) {
	t.Helper()
	root := gitRepo(t)
	writeFiles(t, root, files...)
	r := run(t, root, nil, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	p := project.PathsAt(root)
	text, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p.Config)
	if err != nil {
		t.Fatalf("written config does not load: %v\n%s", err, text)
	}
	return r, string(text), cfg
}

// profileSection returns the text from the profile comment to the first table header.
func profileSection(t *testing.T, text, name string) string {
	t.Helper()
	comment := "# Toolchain profile: " + name + " (built-in; edit or delete these keys)\n"
	i := strings.Index(text, comment)
	if i < 0 {
		t.Fatalf("no profile comment %q in:\n%s", comment, text)
	}
	j := strings.Index(text, "\n[")
	if j < i {
		t.Fatalf("profile keys are not before the first table header:\n%s", text)
	}
	return text[i:j]
}

func TestInitWritesProfileGoForGoMod(t *testing.T) {
	t.Parallel()
	r, text, cfg := initProfile(t, "go.mod")
	section := profileSection(t, text, "go")
	for _, key := range []string{"narrow_check", "verify_hint", "broad_checks", "covering_checks", "rerun", "skip_patterns"} {
		if keyLines(section, key) != 1 || keyLines(text, key) != 1 {
			t.Errorf("key %s not set exactly once under the profile comment:\n%s", key, text)
		}
	}
	if cfg.NarrowCheck != "go test -run 'TestName' ./pkg/" || cfg.Rerun == nil || len(cfg.BroadChecks) == 0 {
		t.Errorf("loaded config lacks the go profile: %+v", cfg)
	}
	if cfg.CheckCmd != "" {
		t.Errorf("check_cmd = %q, want the default empty value", cfg.CheckCmd)
	}
	if !strings.Contains(r.stdout, "  profile      go (detected from go.mod)\n") {
		t.Errorf("output does not name the profile:\n%s", r.stdout)
	}
	if !strings.Contains(text, "# The gate") {
		t.Errorf("comments were lost:\n%s", text)
	}
}

func TestInitWritesProfileGradleForGradlewAndBuildFile(t *testing.T) {
	t.Parallel()
	r, text, cfg := initProfile(t, "gradlew", "build.gradle.kts")
	section := profileSection(t, text, "gradle")
	for _, key := range []string{"check_cmd", "test_reports", "env_allow", "gate_env", "agent_env", "doctor_cmds", "ignored_paths", "skip_patterns"} {
		if keyLines(section, key) != 1 || keyLines(text, key) != 1 {
			t.Errorf("key %s not set exactly once under the profile comment:\n%s", key, text)
		}
	}
	if cfg.CheckCmd != "./gradlew check" {
		t.Errorf("check_cmd = %q", cfg.CheckCmd)
	}
	if !reflect.DeepEqual(cfg.TestReports, []string{"**/build/test-results/**/TEST-*.xml"}) {
		t.Errorf("test_reports = %q", cfg.TestReports)
	}
	if !reflect.DeepEqual(cfg.EnvAllow, []string{"JAVA_HOME", "GRADLE_USER_HOME"}) {
		t.Errorf("env_allow = %q", cfg.EnvAllow)
	}
	if !reflect.DeepEqual(cfg.AgentEnv, []string{"GRADLE_OPTS=-Dorg.gradle.workers.max=2"}) {
		t.Errorf("agent_env = %q", cfg.AgentEnv)
	}
	if !strings.Contains(r.stdout, "  profile      gradle (detected from gradlew and a Gradle build file)\n") {
		t.Errorf("output does not name the profile:\n%s", r.stdout)
	}
}

func TestInitWritesProfileNoneWithoutToolchain(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	writeFiles(t, root, "gradlew") // no Gradle build file: not a Gradle project
	r := run(t, root, nil, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	got, err := os.ReadFile(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	if want := config.RenderDefaultTOML(gitBranch(t, root)); string(got) != want {
		t.Errorf("config differs from the default:\n%s", got)
	}
	if !strings.Contains(r.stdout, "  profile      none (no go.mod or Gradle build detected; no toolchain keys written)\n") {
		t.Errorf("output does not say no profile was chosen:\n%s", r.stdout)
	}
}

func TestInitWithProfileCheckCmdSaysReviewCheckCmd(t *testing.T) {
	t.Parallel()
	// The gradle profile is the one built-in profile that writes check_cmd; go.mod does not.
	r, _, cfg := initProfile(t, "gradlew", "build.gradle.kts")
	if cfg.CheckCmd == "" {
		t.Fatalf("gradle profile wrote no check_cmd; the next-step text cannot be tested")
	}
	if !strings.Contains(r.stdout, "Next: review check_cmd") {
		t.Errorf("output does not say to review check_cmd:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "set check_cmd") {
		t.Errorf("output says to set check_cmd although check_cmd is set:\n%s", r.stdout)
	}
}

func TestInitWithoutCheckCmdSaysSetCheckCmd(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	r := run(t, root, nil, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	if !strings.Contains(r.stdout, "Next: set check_cmd") {
		t.Errorf("output does not say to set check_cmd:\n%s", r.stdout)
	}
}

func TestInitWritesProfileNeverIntoExistingConfig(t *testing.T) {
	t.Parallel()
	for _, files := range [][]string{{"go.mod"}, {"gradlew", "build.gradle"}} {
		root := gitRepo(t)
		writeFiles(t, root, files...)
		p := project.PathsAt(root)
		if err := os.MkdirAll(p.MillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		const existing = "check_cmd = \"make check\"\n"
		if err := os.WriteFile(p.Config, []byte(existing), 0o644); err != nil {
			t.Fatal(err)
		}
		r := run(t, root, nil, "init")
		if r.code != ExitOK {
			t.Fatalf("init: %+v", r)
		}
		got, err := os.ReadFile(p.Config)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != existing {
			t.Errorf("%v: config rewritten:\n%s", files, got)
		}
		if strings.Contains(r.stdout, "  profile ") {
			t.Errorf("%v: claims a profile for a kept config:\n%s", files, r.stdout)
		}
	}
}

func TestInitCreatesRepositoryID(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	id, ok, err := openTestStore(t, root).StoredRepoID(context.Background(), root)
	if err != nil || !ok || !regexp.MustCompile(`^[0-9a-f]{8}$`).MatchString(id) {
		t.Fatalf("repository id after init = %q, ok = %v, err = %v; want 8 hex characters", id, ok, err)
	}
}
