package config

import (
	"strings"
	"testing"
)

const codexAllRoles = "[runner.codex.models]\nplanner = \"gpt-5.5\"\nimplementer = \"gpt-5.5\"\nverifier = \"gpt-5.5\"\nresolver = \"gpt-5.5\"\n"

func TestCodexConfigDefaults(t *testing.T) {
	t.Parallel()
	c := Default().Runner.Codex
	if c.Bin != "codex" || c.Sandbox != "workspace-write" {
		t.Fatalf("defaults = %+v", c)
	}
	if _, set := c.AddDirsSet(); set {
		t.Fatal("add_dirs is set by default")
	}
	if !oneOf("codex", RunnerKinds) {
		t.Fatal("RunnerKinds lacks codex")
	}
}

func TestCodexConfigValidLoads(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[runner]\nkind = \"codex\"\n[runner.codex]\nsandbox = \"danger-full-access\"\nadd_dirs = [\"/tmp/x\"]\n" + codexAllRoles)
	if err != nil {
		t.Fatal(err)
	}
	dirs, set := cfg.Runner.Codex.AddDirsSet()
	if !set || len(dirs) != 1 || dirs[0] != "/tmp/x" || cfg.Runner.Codex.Sandbox != "danger-full-access" {
		t.Fatalf("got %+v", cfg.Runner.Codex)
	}
}

func TestCodexConfigAddDirsUnsetVersusEmpty(t *testing.T) {
	t.Parallel()
	base := "[runner]\nkind = \"codex\"\n"
	cfg, err := Parse(base + codexAllRoles)
	if err != nil {
		t.Fatal(err)
	}
	if _, set := cfg.Runner.Codex.AddDirsSet(); set {
		t.Fatal("unset add_dirs reported as set")
	}
	cfg, err = Parse(base + "[runner.codex]\nadd_dirs = []\n" + codexAllRoles)
	if err != nil {
		t.Fatal(err)
	}
	if dirs, set := cfg.Runner.Codex.AddDirsSet(); !set || len(dirs) != 0 {
		t.Fatalf("empty add_dirs = %v, %v", dirs, set)
	}
}

func TestCodexConfigRolesAcceptsCodex(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[runner.roles]\nplanner = \"codex\"\n[runner.codex.models]\nplanner = \"gpt-5.5\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runner.KindFor("planner") != "codex" {
		t.Fatal("planner not on codex")
	}
}

func TestCodexConfigValidationErrors(t *testing.T) {
	t.Parallel()
	cases := []struct{ name, toml, want string }{
		{"missing model", "[runner.roles]\nplanner = \"codex\"\n", "runner.codex.models.planner is required because the planner runs on codex; set it to a model listed by `codex debug models`"},
		{"unknown role", "[runner.codex.models]\nbogus = \"gpt-5.5\"\n", "runner.codex.models.bogus: unknown role"},
		{"whitespace slug", "[runner.codex.models]\nplanner = \"gpt 5\"\n", "runner.codex.models.planner"},
		{"bad sandbox", "[runner.codex]\nsandbox = \"read-only\"\n", "runner.codex.sandbox must be one of"},
		{"relative add_dir", "[runner.codex]\nadd_dirs = [\"rel/dir\"]\n", "runner.codex.add_dirs[0] must be an absolute path"},
		{"empty bin", "[runner.roles]\nplanner = \"codex\"\n[runner.codex]\ncodex_bin = \"\"\n[runner.codex.models]\nplanner = \"gpt-5.5\"\n", "runner.codex.codex_bin must not be empty"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tc.toml)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestCodexConfigFixerModelIgnored(t *testing.T) {
	t.Parallel()
	if _, err := Parse("[runner]\nkind = \"codex\"\n" + codexAllRoles + "fixer = \"gpt-5.5\"\n"); err != nil {
		t.Fatal(err)
	}
}
