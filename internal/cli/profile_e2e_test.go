package cli

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
)

const profE2EPlan = `{
  "goal": "Profile checks",
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["go test ./x/"], "owns": ["a.go"], "size": "S"}
  ]
}`

const profE2ENarrowPlan = `{
  "goal": "Profile checks",
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["go test -run X ./x/"], "owns": ["a.go"], "size": "S"}
  ]
}`

// profE2EInit runs init in a temporary repo holding files, then sets check_cmd = "make check"
// in the written config. It returns the repo root and the init result.
func profE2EInit(t *testing.T, files ...string) (string, result) {
	t.Helper()
	root := gitRepo(t)
	writeFiles(t, root, files...)
	r := run(t, root, nil, "init")
	if r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	path := project.PathsAt(root).Config
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	s := string(text)
	line := `check_cmd = "make check"`
	if re := regexp.MustCompile(`(?m)^check_cmd\s*=.*$`); re.MatchString(s) {
		s = re.ReplaceAllLiteralString(s, line)
	} else {
		s = line + "\n" + s
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(path); err != nil {
		t.Fatalf("edited config does not load: %v\n%s", err, s)
	}
	return root, r
}

func TestGoProfileFromInitWarnsAboutBroadChecks(t *testing.T) {
	t.Parallel()
	root, _ := profE2EInit(t, "go.mod")
	want := "warning: task \"a\" check \"go test ./x/\" is a broad test run (matches broad_checks), but the gate already runs check_cmd (make check) over everything; narrow it, e.g. `go test -run 'TestName' ./pkg/`"
	r := run(t, root, nil, "plan", "--file", writePlan(t, profE2EPlan))
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if !strings.Contains(r.stdout, want) {
		t.Errorf("want warning %q:\n%s", want, r.stdout)
	}
	root2, _ := profE2EInit(t, "go.mod")
	n := run(t, root2, nil, "plan", "--file", writePlan(t, profE2ENarrowPlan))
	if n.code != ExitOK || strings.Contains(n.stdout, "warning:") {
		t.Errorf("narrow check should not warn: %+v", n)
	}
}

func TestNoProfileGivesNoToolAdvice(t *testing.T) {
	t.Parallel()
	root, init := profE2EInit(t)
	if !strings.Contains(init.stdout, "  profile      none") {
		t.Errorf("init output does not say profile none:\n%s", init.stdout)
	}
	r := run(t, root, nil, "plan", "--file", writePlan(t, profE2EPlan))
	if r.code != ExitOK || strings.Contains(r.stdout, "warning:") || r.stderr != "" {
		t.Errorf("plan without a profile: %+v", r)
	}
}

func TestGradleProfileFromInitSetsGateEnvAndEnvAllow(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	writeFiles(t, root, "gradlew", "settings.gradle.kts")
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg, err := config.Load(project.PathsAt(root).Config)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range cfg.GateEnv {
		if e == "GRADLE_OPTS=-Dorg.gradle.daemon.idletimeout=60000" {
			found = true
		}
	}
	if !found {
		t.Errorf("GateEnv = %q, want GRADLE_OPTS=-Dorg.gradle.daemon.idletimeout=60000", cfg.GateEnv)
	}
	if !reflect.DeepEqual(cfg.EnvAllow, []string{"JAVA_HOME", "GRADLE_USER_HOME"}) {
		t.Errorf("EnvAllow = %q, want JAVA_HOME and GRADLE_USER_HOME", cfg.EnvAllow)
	}
}

func TestToolchainDetectionOnlyInProfile(t *testing.T) {
	t.Parallel()
	repo := filepath.Join("..", "..")
	err := filepath.WalkDir(repo, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == ".mill" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(repo, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for i, line := range strings.Split(string(src), "\n") {
			trim := strings.TrimSpace(line)
			if !strings.Contains(line, "project.IsGradle(") && !strings.Contains(line, "IsGradle(") {
				continue
			}
			if strings.HasPrefix(trim, "//") || strings.HasPrefix(trim, "func IsGradle(") {
				continue // a comment or the definition itself
			}
			if !strings.HasPrefix(rel, "internal/profile/") {
				t.Errorf("%s:%d calls IsGradle outside internal/profile: %s", rel, i+1, trim)
			}
		}
		if rel == "internal/planner/planner.go" {
			text := string(src)
			i := strings.Index(text, "type Options struct {")
			if i < 0 {
				t.Fatalf("planner.Options not found in %s", rel)
			}
			j := strings.Index(text[i:], "\n}")
			if j < 0 {
				t.Fatalf("end of planner.Options not found in %s", rel)
			}
			if regexp.MustCompile(`(?m)^\s*Gradle\s`).MatchString(text[i : i+j]) {
				t.Errorf("planner.Options still has a Gradle field")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
