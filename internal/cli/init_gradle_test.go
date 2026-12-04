package cli

import (
	"os"
	"path/filepath"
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

func TestInitGradleSuggestsGradleConfig(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	writeFiles(t, root, "gradlew", "settings.gradle.kts")
	r := run(t, root, nil, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	p := project.PathsAt(root)
	cfg, err := config.Load(p.Config)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.CheckCmd != "./gradlew check" {
		t.Errorf("check_cmd = %q", cfg.CheckCmd)
	}
	if len(cfg.TestReports) != 1 || cfg.TestReports[0] != "**/build/test-results/**/TEST-*.xml" {
		t.Errorf("test_reports = %q", cfg.TestReports)
	}
	if !strings.Contains(r.stdout, "./gradlew check") {
		t.Errorf("output does not mention the suggestion: %s", r.stdout)
	}
	text, _ := os.ReadFile(p.Config)
	if !strings.Contains(string(text), "# The gate") {
		t.Errorf("comments were lost:\n%s", text)
	}
}

func TestInitGoModKeepsDefaultConfig(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	writeFiles(t, root, "go.mod")
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	got, err := os.ReadFile(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	if want := config.RenderDefaultTOML(gitBranch(t, root)); string(got) != want {
		t.Errorf("config differs from the default:\n%s", got)
	}
}

func TestInitGradleKeepsExistingConfig(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	writeFiles(t, root, "gradlew", "build.gradle")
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
	got, _ := os.ReadFile(p.Config)
	if string(got) != existing {
		t.Errorf("config rewritten:\n%s", got)
	}
	if strings.Contains(r.stdout, "suggested") {
		t.Errorf("claims a suggestion for a kept config: %s", r.stdout)
	}
}
