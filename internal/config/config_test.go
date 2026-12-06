package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/price"
)

func TestDefaultTOMLMatchesDefault(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(DefaultTOML)
	if err != nil {
		t.Fatalf("DefaultTOML does not parse: %v", err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("DefaultTOML and Default() differ:\n toml: %+v\n code: %+v", cfg, Default())
	}
}

func TestEmptyFileGivesDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg, Default()) {
		t.Fatalf("empty config = %+v, want defaults", cfg)
	}
}

func TestOverrides(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(`
check_cmd = "go test ./..."
max_parallel = 4
[budget]
count = "all"
[budget.attempt]
tokens = 100
[budget.size.S]
attempt = { usd = 0.5 }
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.CheckCmd != "go test ./..." || cfg.MaxParallel != 4 {
		t.Fatalf("top-level overrides not applied: %+v", cfg)
	}
	if cfg.Budget.Count != budget.CountAll {
		t.Fatalf("count = %q", cfg.Budget.Count)
	}
	// Untouched fields keep their defaults.
	if cfg.MaxAttempts != 3 || cfg.Budget.Attempt.USD != 2 {
		t.Fatalf("defaults lost: %+v", cfg)
	}
	// A file that sets budget.size replaces the default size map.
	if _, ok := cfg.Budget.Size["M"]; ok {
		t.Fatal("budget.size.M kept from defaults although the file set budget.size")
	}
	// S: usd from the size, tokens from the attempt default.
	if got := cfg.AttemptBudget("S"); got != (budget.Limits{USD: 0.5, Tokens: 100}) {
		t.Fatalf("AttemptBudget(S) = %+v", got)
	}
	// A size with no entry uses the attempt defaults.
	if got := cfg.AttemptBudget("M"); got != (budget.Limits{USD: 2, Tokens: 100}) {
		t.Fatalf("AttemptBudget(M) = %+v", got)
	}
}

func TestAttemptBudgetDefaults(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if got := cfg.AttemptBudget("S"); got != (budget.Limits{USD: 1, Tokens: 200_000}) {
		t.Fatalf("S = %+v", got)
	}
	if got := cfg.AttemptBudget("L"); got != (budget.Limits{USD: 2, Tokens: 400_000}) {
		t.Fatalf("L (no size entry) = %+v", got)
	}
	if cfg.Model("M") != "opus" || cfg.Model("L") != "" {
		t.Fatalf("Model mapping wrong")
	}
}

func TestUnknownKeysRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("check_cmmd = \"typo\"\n[budget.attempt]\ntokenz = 5\n")
	if err == nil {
		t.Fatal("unknown keys accepted")
	}
	for _, k := range []string{"check_cmmd", "budget.attempt.tokenz"} {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error %q does not name %q", err, k)
		}
	}
}

func TestValidationErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, toml, want string
	}{
		{"max_parallel", "max_parallel = 0", "max_parallel"},
		{"max_attempts", "max_attempts = 0", "max_attempts"},
		{"start_children_on", `start_children_on = "merged"`, `start_children_on = "merged" is not supported yet; use "verified"`},
		{"runner kind", "[runner]\nkind = \"gpt\"", "runner.kind"},
		{"fake needs script", "[runner]\nkind = \"fake\"", "fake_script"},
		{"host kind", "[host]\nkind = \"screen\"", "host.kind"},
		{"count", "[budget]\ncount = \"some\"", "budget.count"},
		{"negative usd", "[budget.task]\nusd = -1.0", "budget.task"},
		{"negative size tokens", "[budget.size.S]\nattempt = { tokens = -5 }", "budget.size.S.attempt"},
		{"unknown size", "[budget.size.XL]\nattempt = { usd = 1.0 }", "budget.size.XL"},
		{"empty model", "[sizes.S]\nmodel = \"\"", "sizes.S.model"},
		{"empty base", `base_branch = ""`, "base_branch"},
		{"bad toml", "max_parallel = ", "parse config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tt.toml)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want mention of %q", err, tt.want)
			}
		})
	}
}

func TestLoadRejectsUnsupportedValues(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name, toml, want string
	}{
		{"published", `start_children_on = "published"`, `start_children_on = "published" is not supported yet; use "verified"`},
		{"unknown", `start_children_on = "merged"`, `start_children_on = "merged" is not supported yet; use "verified"`},
		{"empty", `start_children_on = ""`, `start_children_on = "" is not supported yet; use "verified"`},
		{"fixer runner opencode", "[runner.roles]\nfixer = \"opencode\"\n", fixerRoleUnsupported("opencode")},
		{"fixer runner claude", "[runner.roles]\nfixer = \"claude\"\n", fixerRoleUnsupported("claude")},
		{"fixer runner fake", "[runner.roles]\nfixer = \"fake\"\n", fixerRoleUnsupported("fake")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(tt.toml), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := Load(p); err == nil || err.Error() != tt.want {
				t.Fatalf("Load error = %v, want %q", err, tt.want)
			}
		})
	}
}

func fixerRoleUnsupported(v string) string {
	return `runner.roles.fixer = "` + v + `" is not supported yet; use runner.roles.implementer (fix attempts run on the implementer's runner)`
}

func TestOpencodeConfigNeedsNoFixerModel(t *testing.T) {
	t.Parallel()
	models := "[runner]\nkind = \"opencode\"\n[runner.opencode.models]\nplanner = \"a/b\"\nimplementer = \"a/b\"\nverifier = \"a/b\"\nresolver = \"a/b\"\n"
	if _, err := Parse(models); err != nil {
		t.Fatalf("opencode config without a fixer model: %v", err)
	}
	if _, err := Parse(models + "fixer = \"a/b\"\n"); err != nil {
		t.Fatalf("opencode config with a legacy fixer model: %v", err)
	}
}

func TestDefaultConfigDoesNotOfferPublishedStartMode(t *testing.T) {
	t.Parallel()
	if strings.Contains(DefaultTOML, `"published"`) {
		t.Fatal(`default config offers "published"`)
	}
}

func TestLoadAcceptsCIRestackGateWithoutStatusHook(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(`restack_gate = "ci"`)
	if err != nil || cfg.RestackGateCI() {
		t.Fatalf("Parse = %v, RestackGateCI = %v; want it to load and fall back to local", err, cfg.RestackGateCI())
	}
}

func TestValidationReportsAllErrors(t *testing.T) {
	t.Parallel()
	_, err := Parse("max_parallel = 0\nmax_attempts = 0\n")
	if err == nil || !strings.Contains(err.Error(), "max_parallel") || !strings.Contains(err.Error(), "max_attempts") {
		t.Fatalf("want both errors, got %v", err)
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte(`check_cmd = "make check"`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil || cfg.CheckCmd != "make check" {
		t.Fatalf("Load = %+v, %v", cfg, err)
	}
	if _, err := Load(filepath.Join(dir, "missing.toml")); err == nil {
		t.Fatal("missing file accepted")
	}
}

func TestWorktreeTimeoutAndEnvSettings(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(`
worktree_root = "~/wt"
gate_timeout = "90s"
env_allow = ["GOPROXY", "NPM_TOKEN"]
[runner]
claude_bin = "/opt/claude"
attempt_timeout = "1h"
`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GateTimeout.Duration != 90*time.Second || cfg.Runner.AttemptTimeout.Duration != time.Hour {
		t.Fatalf("durations = %v, %v", cfg.GateTimeout, cfg.Runner.AttemptTimeout)
	}
	if cfg.Runner.ClaudeBin != "/opt/claude" || len(cfg.EnvAllow) != 2 {
		t.Fatalf("cfg = %+v", cfg)
	}
	got := cfg.Worktrees("/src/myrepo", "/home/u")
	if filepath.Dir(got) != "/home/u/wt" || !strings.HasPrefix(filepath.Base(got), "myrepo-") {
		t.Fatalf("Worktrees = %q", got)
	}
}

func TestWorktreesDefaultAndUnique(t *testing.T) {
	t.Parallel()
	cfg := Default()
	a := cfg.Worktrees("/src/a/repo", "/home/u")
	b := cfg.Worktrees("/src/b/repo", "/home/u")
	if filepath.Dir(a) != "/home/u/.cache/mill/worktrees" {
		t.Fatalf("default worktree root = %q", a)
	}
	if a == b {
		t.Fatal("two repos with the same name share a worktree directory")
	}
	if a != cfg.Worktrees("/src/a/repo", "/home/u") {
		t.Fatal("worktree directory is not stable")
	}
}

func TestTimeoutAndEnvValidation(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"bad duration", `gate_timeout = "soon"`, "parse config"},
		{"zero gate timeout", `gate_timeout = "0s"`, "gate_timeout"},
		{"zero attempt timeout", "[runner]\nattempt_timeout = \"0s\"", "attempt_timeout"},
		{"zero api timeout", "[runner]\napi_timeout = \"0s\"", "runner.api_timeout must be > 0"},
		{"empty claude bin", "[runner]\nclaude_bin = \"\"", "claude_bin"},
		{"bad env key", `env_allow = ["NOT-VALID"]`, "env_allow"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(tt.toml); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestPricesOverridesParseAndValidate(t *testing.T) {
	t.Parallel()
	cfg, err := Parse(`
[prices.opus]
input = 1.5
output = 2
cache_write_5m = 3
cache_write_1h = 4
cache_read = 0.5
`)
	if err != nil {
		t.Fatal(err)
	}
	want := price.Rates{Input: 1.5, Output: 2, CacheWrite5m: 3, CacheWrite1h: 4, CacheRead: 0.5}
	if cfg.Prices["opus"] != want {
		t.Fatalf("prices = %+v", cfg.Prices)
	}
	if len(Default().Prices) != 0 {
		t.Fatal("Default() has price overrides")
	}
	if _, err := Parse("[prices.opus]\ncache_read = -1\n"); err == nil || !strings.Contains(err.Error(), "prices.opus.cache_read") {
		t.Fatalf("negative price: %v", err)
	}
	if _, err := Parse("[prices.opus]\nbogus = 1\n"); err == nil {
		t.Fatal("unknown price key accepted")
	}
}

func TestOwnsPolicyDefaultsToWarnAndIsValidated(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil || cfg.OwnsPolicy != "warn" {
		t.Fatalf("default = %q, %v", cfg.OwnsPolicy, err)
	}
	for _, v := range []string{"enforce", "off"} {
		cfg, err := Parse(`owns_policy = "` + v + `"`)
		if err != nil || cfg.OwnsPolicy != v {
			t.Fatalf("%s: %q, %v", v, cfg.OwnsPolicy, err)
		}
	}
	if _, err := Parse(`owns_policy = "strict"`); err == nil || !strings.Contains(err.Error(), "owns_policy") {
		t.Fatalf("err = %v", err)
	}
}

func TestGateTriageSettingsDefaultOnAndAreBooleans(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil || !cfg.GateRerun || !cfg.GateCheckBase {
		t.Fatalf("defaults: rerun=%v check_base=%v, %v", cfg.GateRerun, cfg.GateCheckBase, err)
	}
	cfg, err = Parse("gate_rerun = false\ngate_check_base = false\n")
	if err != nil || cfg.GateRerun || cfg.GateCheckBase {
		t.Fatalf("overrides: rerun=%v check_base=%v, %v", cfg.GateRerun, cfg.GateCheckBase, err)
	}
	for _, text := range []string{`gate_rerun = "yes"`, `gate_check_base = 1`} {
		if _, err := Parse(text); err == nil {
			t.Fatalf("%s accepted", text)
		}
	}
}

func TestCleanOnLandDefaultsToAllAndIsValidated(t *testing.T) {
	t.Parallel()
	if got := Default().CleanOnLand; got != "all" {
		t.Errorf("default clean_on_land = %q, want all", got)
	}
	for _, v := range []string{"all", "local", "off"} {
		cfg, err := Parse(`clean_on_land = "` + v + `"`)
		if err != nil || cfg.CleanOnLand != v {
			t.Errorf("clean_on_land = %q: cfg %q, err %v", v, cfg.CleanOnLand, err)
		}
	}
	if _, err := Parse(`clean_on_land = "remote"`); err == nil || !strings.Contains(err.Error(), "clean_on_land") {
		t.Errorf("invalid clean_on_land accepted: %v", err)
	}
}

func TestRestackGateDefaultsToLocalAndIsValidated(t *testing.T) {
	t.Parallel()
	if got := Default().RestackGate; got != "local" {
		t.Errorf("default restack_gate = %q, want local", got)
	}
	cfg, err := Parse("")
	if err != nil || cfg.RestackGate != "local" {
		t.Errorf("empty file: restack_gate %q, err %v; want local", cfg.RestackGate, err)
	}
	for _, v := range []string{"local", "ci"} {
		cfg, err := Parse(`restack_gate = "` + v + `"`)
		if err != nil || cfg.RestackGate != v {
			t.Errorf("restack_gate = %q: cfg %q, err %v", v, cfg.RestackGate, err)
		}
	}
	_, err = Parse(`restack_gate = "remote"`)
	if err == nil {
		t.Fatal("restack_gate = \"remote\" accepted, want an error")
	}
	for _, want := range []string{"restack_gate", "local", "ci", "remote"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}

func TestRestackGateCIRequiresCIAndStatusHook(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"", false},
		{`restack_gate = "local"`, false},
		{"restack_gate = \"local\"\nstatus = \"./status.sh\"", false},
		{`restack_gate = "ci"`, false},
		{"restack_gate = \"ci\"\nstatus = \"./status.sh\"", true},
	} {
		cfg, err := Parse(tc.text)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.text, err)
		}
		if got := cfg.RestackGateCI(); got != tc.want {
			t.Errorf("Parse(%q).RestackGateCI() = %v, want %v", tc.text, got, tc.want)
		}
	}
}

func TestDefaultTOMLDocumentsRestackGate(t *testing.T) {
	t.Parallel()
	if !strings.Contains(DefaultTOML, `# restack_gate = "local"`) {
		t.Errorf("DefaultTOML does not document restack_gate")
	}
}

func TestModelsDefaultMapping(t *testing.T) {
	t.Parallel()
	cfg := Default()
	want := map[[2]string]string{
		{"S", "low"}: "haiku", {"S", "medium"}: "sonnet", {"S", "high"}: "opus",
		{"M", "low"}: "sonnet", {"M", "medium"}: "opus", {"M", "high"}: "opus",
	}
	for k, w := range want {
		got, why := cfg.TaskModel(k[0], k[1], "")
		if got != w || why != "mapping "+k[0]+"/"+k[1] {
			t.Errorf("TaskModel(%s, %s) = %q, %q; want %q", k[0], k[1], got, why, w)
		}
	}
	if cfg.Model("S") != "sonnet" || cfg.Model("M") != "opus" {
		t.Errorf("Model() does not return the medium mapping")
	}
}

func TestModelsMissingEntryNamesKeyToAdd(t *testing.T) {
	t.Parallel()
	got, why := Default().TaskModel("L", "high", "")
	if got != "" || !strings.Contains(why, "models") || !strings.Contains(why, "L") || !strings.Contains(why, "high") {
		t.Fatalf("TaskModel(L, high) = %q, %q", got, why)
	}
}

func TestModelsOverrideWins(t *testing.T) {
	t.Parallel()
	got, why := Default().TaskModel("S", "low", "claude-opus-5-5")
	if got != "claude-opus-5-5" || why != "override" {
		t.Fatalf("got %q, %q", got, why)
	}
}

func TestSizesFallbackMapsEveryComplexity(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[sizes.S]\nmodel = \"x\"\n")
	if err != nil {
		t.Fatal(err)
	}
	for _, cx := range Complexities {
		got, why := cfg.TaskModel("S", cx, "")
		if got != "x" || why != "mapping S/"+cx+" (sizes fallback)" {
			t.Errorf("TaskModel(S, %s) = %q, %q", cx, got, why)
		}
	}
	if got, why := cfg.TaskModel("M", "low", ""); got != "" || !strings.Contains(why, "sizes.M") {
		t.Errorf("TaskModel(M, low) = %q, %q; want no model and a hint", got, why)
	}
}

func TestModelsSectionIgnoresSizes(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[sizes.S]\nmodel = \"x\"\n[models.S]\nlow = \"y\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if got, why := cfg.TaskModel("S", "low", ""); got != "y" || why != "mapping S/low" {
		t.Fatalf("TaskModel(S, low) = %q, %q", got, why)
	}
	if got, _ := cfg.TaskModel("S", "medium", ""); got != "" {
		t.Fatalf("TaskModel(S, medium) = %q, want no mapping (sizes ignored, defaults replaced)", got)
	}
}

func TestModelsValidation(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"unknown complexity", "[models.S]\nextreme = \"opus\"", "models.S.extreme"},
		{"empty model", "[models.S]\nlow = \"\"", "models.S.low"},
		{"unknown size", "[models.XL]\nlow = \"opus\"", "models.XL"},
		{"empty tiers", "model_tiers = []", "model_tiers"},
		{"duplicate tiers", "model_tiers = [\"a\", \"a\"]", "model_tiers"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tt.toml)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want mention of %q", err, tt.want)
			}
		})
	}
}

func TestRolesConfigDefaultsAndValidation(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if cfg.Roles.Planner != "opus" || cfg.Roles.VerifierMin != "sonnet" {
		t.Fatalf("roles = %+v", cfg.Roles)
	}
	cfg, err := Parse("[roles]\nplanner = \"sonnet\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Roles.Planner != "sonnet" || cfg.Roles.VerifierMin != "sonnet" {
		t.Fatalf("roles = %+v", cfg.Roles)
	}
	for _, key := range []string{"planner", "verifier_min"} {
		_, err := Parse("[roles]\n" + key + " = \"\"\n")
		if err == nil || !strings.Contains(err.Error(), "roles."+key) {
			t.Errorf("empty roles.%s: err = %v", key, err)
		}
	}
}

func TestTierFindsFirstContainedName(t *testing.T) {
	t.Parallel()
	cfg := Default()
	for model, want := range map[string]int{"haiku": 0, "sonnet": 1, "claude-opus-5-5": 2, "gpt-x": -1} {
		if got := cfg.Tier(model); got != want {
			t.Errorf("Tier(%q) = %d, want %d", model, got, want)
		}
	}
}

func TestEscalateMovesUpTiersCappedAtTop(t *testing.T) {
	t.Parallel()
	cfg := Default()
	tests := []struct {
		model string
		steps int
		want  string
	}{
		{"haiku", 1, "sonnet"},
		{"sonnet", 5, "opus"},
		{"claude-opus-5-5", 1, "claude-opus-5-5"},
		{"gpt-x", 2, "gpt-x"},
		{"haiku", 0, "haiku"},
	}
	for _, tt := range tests {
		if got := cfg.Escalate(tt.model, tt.steps); got != tt.want {
			t.Errorf("Escalate(%q, %d) = %q, want %q", tt.model, tt.steps, got, tt.want)
		}
	}
}

func TestVerifierModelIsHigherOfImplAndMinimum(t *testing.T) {
	t.Parallel()
	cfg := Default()
	for impl, want := range map[string]string{"haiku": "sonnet", "sonnet": "sonnet", "opus": "opus", "gpt-x": "gpt-x"} {
		if got := cfg.VerifierModel(impl); got != want {
			t.Errorf("VerifierModel(%q) = %q, want %q", impl, got, want)
		}
	}
}

func TestDefaultTOMLHasModelsAndRoles(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"[models]", "[roles]", "model_tiers"} {
		if !strings.Contains(DefaultTOML, s) {
			t.Errorf("DefaultTOML lacks %s", s)
		}
	}
	if strings.Contains(DefaultTOML, "\n[sizes.") {
		t.Error("DefaultTOML still has [sizes.*] blocks")
	}
}

func TestMaxParallelGatesDefaultsToOne(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.MaxParallelGates != 1 {
		t.Fatalf("MaxParallelGates = %d, want 1", cfg.MaxParallelGates)
	}
	cfg, err = Parse("max_parallel_gates = 3")
	if err != nil || cfg.MaxParallelGates != 3 {
		t.Fatalf("Parse(max_parallel_gates = 3) = %d, %v; want 3", cfg.MaxParallelGates, err)
	}
}

func TestMergeCheckCmdDefaultsToOff(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.MergeCheckCmd != "" || Default().MergeCheckCmd != "" {
		t.Fatalf("MergeCheckCmd = %q (default %q), want empty", cfg.MergeCheckCmd, Default().MergeCheckCmd)
	}
	if !strings.Contains(DefaultTOML, "# merge_check_cmd = \"\"") {
		t.Fatal("DefaultTOML does not document merge_check_cmd")
	}
	cfg, err = Parse(`merge_check_cmd = "go vet ./..."`)
	if err != nil || cfg.MergeCheckCmd != "go vet ./..." {
		t.Fatalf("Parse(merge_check_cmd) = %q, %v; want go vet ./...", cfg.MergeCheckCmd, err)
	}
}

func TestMergeCheckTaskChecksParsesAndDefaultsToOff(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.MergeCheckTaskChecks || Default().MergeCheckTaskChecks {
		t.Fatalf("MergeCheckTaskChecks = %v (default %v), want false", cfg.MergeCheckTaskChecks, Default().MergeCheckTaskChecks)
	}
	if !strings.Contains(DefaultTOML, "# merge_check_task_checks = false") {
		t.Fatal("DefaultTOML does not document merge_check_task_checks")
	}
	cfg, err = Parse("merge_check_task_checks = true")
	if err != nil || !cfg.MergeCheckTaskChecks {
		t.Fatalf("Parse(merge_check_task_checks = true) = %v, %v; want true", cfg.MergeCheckTaskChecks, err)
	}
}

func TestVerifierShareDefaultsToQuarter(t *testing.T) {
	t.Parallel()
	if got := Default().Budget.VerifierShare; got != 0.25 {
		t.Fatalf("default verifier_share = %v, want 0.25", got)
	}
}

func TestVerifierBudgetScalesAttemptLimits(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if got := cfg.VerifierBudget("M"); got != (budget.Limits{USD: 0.75, Tokens: 150_000}) {
		t.Fatalf("VerifierBudget(M) = %+v, want {USD: 0.75, Tokens: 150000}", got)
	}
}

func TestVerifierBudgetKeepsUnlimitedUnitZeroAndRoundsTokensUp(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[budget.attempt]\nusd = 0\ntokens = 1001\n")
	if err != nil {
		t.Fatal(err)
	}
	// Size L has no entry, so it uses the attempt limits: no USD limit, 1001 tokens.
	if got := cfg.VerifierBudget("L"); got != (budget.Limits{USD: 0, Tokens: 251}) {
		t.Fatalf("VerifierBudget(L) = %+v, want {USD: 0, Tokens: 251} (250.25 rounded up)", got)
	}
}

func TestVerifierShareOutsideZeroToOneIsRejected(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0", "-0.1", "1.5"} {
		_, err := Parse("[budget]\nverifier_share = " + v + "\n")
		if err == nil || !strings.Contains(err.Error(), "budget.verifier_share") || !strings.Contains(err.Error(), v) {
			t.Errorf("verifier_share = %s: err = %v, want a budget.verifier_share error naming the value", v, err)
		}
	}
}

func TestVerifierShareOneIsAccepted(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[budget]\nverifier_share = 1\n")
	if err != nil || cfg.Budget.VerifierShare != 1 {
		t.Fatalf("verifier_share = 1: share %v, err %v", cfg.Budget.VerifierShare, err)
	}
}

func TestDefaultTOMLDocumentsVerifierShareUnderBudget(t *testing.T) {
	t.Parallel()
	line := "verifier_share = 0.25   # share of a task size's attempt limits reserved before the verifier runs (0 < share <= 1)"
	budgetAt := strings.Index(DefaultTOML, "\n[budget]\n")
	lineAt := strings.Index(DefaultTOML, line)
	nextAt := strings.Index(DefaultTOML, "\n[budget.attempt]")
	if budgetAt < 0 || lineAt < budgetAt || lineAt > nextAt {
		t.Fatalf("DefaultTOML lacks %q under [budget]", line)
	}
}

func TestMaxParallelGatesBelowOneIsRejected(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0", "-1"} {
		_, err := Parse("max_parallel_gates = " + v)
		if err == nil || !strings.Contains(err.Error(), "max_parallel_gates must be >= 1, got "+v) {
			t.Errorf("max_parallel_gates = %s: err = %v, want a clear >= 1 error", v, err)
		}
	}
}

func TestGateNiceDefaultsByPlatform(t *testing.T) {
	t.Parallel()
	want := 0
	if runtime.GOOS == "darwin" || runtime.GOOS == "linux" {
		want = 10
	}
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GateNice != want {
		t.Fatalf("default gate_nice = %d on %s, want %d", cfg.GateNice, runtime.GOOS, want)
	}
}

func TestGateNiceParsesZeroAndPositive(t *testing.T) {
	t.Parallel()
	for _, n := range []int{0, 5, 19} {
		cfg, err := Parse(fmt.Sprintf("gate_nice = %d", n))
		if err != nil {
			t.Fatalf("gate_nice = %d: %v", n, err)
		}
		if cfg.GateNice != n {
			t.Fatalf("gate_nice = %d parsed as %d", n, cfg.GateNice)
		}
	}
}

func TestGateNiceNegativeRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("gate_nice = -1")
	if err == nil || !strings.Contains(err.Error(), "gate_nice must be >= 0") {
		t.Fatalf("gate_nice = -1: err = %v, want a gate_nice validation error", err)
	}
}

func TestImplementerRunsCheckDefaultsFalseAndParses(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil || cfg.ImplementerRunsCheck {
		t.Fatalf("default implementer_runs_check = %v, %v; want false", cfg.ImplementerRunsCheck, err)
	}
	cfg, err = Parse(DefaultTOML)
	if err != nil || cfg.ImplementerRunsCheck {
		t.Fatalf("DefaultTOML implementer_runs_check = %v, %v; want false", cfg.ImplementerRunsCheck, err)
	}
	cfg, err = Parse("implementer_runs_check = true\n")
	if err != nil || !cfg.ImplementerRunsCheck {
		t.Fatalf("implementer_runs_check = true parsed as %v, %v", cfg.ImplementerRunsCheck, err)
	}
	if _, err := Parse(`implementer_runs_check = "yes"`); err == nil {
		t.Fatal(`implementer_runs_check = "yes" parsed; want a type error`)
	}
}

func TestMaxInFlightDefaultsToAgentsPlusGates(t *testing.T) {
	t.Parallel()
	if got := Default().MaxInFlight; got != 3 {
		t.Fatalf("Default().MaxInFlight = %d, want 3 (max_parallel 2 + max_parallel_gates 1)", got)
	}
	cfg, err := Parse("max_parallel = 4\nmax_parallel_gates = 2\n")
	if err != nil || cfg.MaxInFlight != 6 {
		t.Fatalf("Parse(max_parallel = 4, max_parallel_gates = 2) MaxInFlight = %d, %v; want 6", cfg.MaxInFlight, err)
	}
	cfg, err = Parse("max_parallel = 2\nmax_in_flight = 5\n")
	if err != nil || cfg.MaxInFlight != 5 {
		t.Fatalf("Parse(max_in_flight = 5) = %d, %v; want 5", cfg.MaxInFlight, err)
	}
	cfg, err = Parse("max_parallel = 2\nmax_in_flight = 2\n")
	if err != nil || cfg.MaxInFlight != 2 {
		t.Fatalf("Parse(max_in_flight = max_parallel) = %d, %v; want 2", cfg.MaxInFlight, err)
	}
}

func TestMaxInFlightBelowMaxParallelIsRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("max_parallel = 3\nmax_in_flight = 2\n")
	if err == nil || !strings.Contains(err.Error(), "max_in_flight must be >= max_parallel (3), got 2") {
		t.Fatalf("err = %v, want a max_in_flight >= max_parallel error", err)
	}
}

func TestHookSettingsDefaultToNoHooksAndSixtySecondTimeout(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.OnPublish != "" || cfg.OnUpdate != "" || cfg.HookEnv != nil {
		t.Fatalf("hooks = %q, %q, %v; want none", cfg.OnPublish, cfg.OnUpdate, cfg.HookEnv)
	}
	if cfg.HookTimeout.Duration != 60*time.Second {
		t.Fatalf("hook_timeout = %v, want 60s", cfg.HookTimeout)
	}
}

func TestHookSettingsLoadFromConfigFile(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.toml")
	text := `on_publish = "make notify"
on_update = "./hooks/update.sh"
hook_env = ["SLACK_WEBHOOK", "_TOKEN2"]
hook_timeout = "5m"
`
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.OnPublish != "make notify" || cfg.OnUpdate != "./hooks/update.sh" {
		t.Fatalf("on_publish, on_update = %q, %q", cfg.OnPublish, cfg.OnUpdate)
	}
	if !reflect.DeepEqual(cfg.HookEnv, []string{"SLACK_WEBHOOK", "_TOKEN2"}) {
		t.Fatalf("hook_env = %v", cfg.HookEnv)
	}
	if cfg.HookTimeout.Duration != 5*time.Minute {
		t.Fatalf("hook_timeout = %v, want 5m", cfg.HookTimeout)
	}
}

func TestHookTimeoutMustBePositiveInConfigFile(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0s", "-1m"} {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte(`hook_timeout = "`+v+`"`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		if err == nil || !strings.Contains(err.Error(), "hook_timeout") {
			t.Errorf("hook_timeout = %s: Load err = %v, want a hook_timeout error", v, err)
		}
	}
}

func TestHookEnvRejectsInvalidNamesNamingEntryAndKey(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"NOT-VALID", "1LEADING_DIGIT", "HAS SPACE", ""} {
		_, err := Parse("hook_env = [\"" + name + "\"]")
		if err == nil || !strings.Contains(err.Error(), "hook_env") || !strings.Contains(err.Error(), strconv.Quote(name)) {
			t.Errorf("hook_env entry %q: err = %v, want an error naming the key and the entry", name, err)
		}
	}
}

func TestHookEnvAcceptsLettersDigitsAndUnderscores(t *testing.T) {
	t.Parallel()
	if _, err := Parse(`hook_env = ["A", "_b", "C_9"]`); err != nil {
		t.Fatalf("valid hook_env rejected: %v", err)
	}
}

func TestAPITimeoutDefaultAndLoad(t *testing.T) {
	t.Parallel()
	if got := Default().Runner.APITimeout.Duration; got != 15*time.Minute {
		t.Fatalf("default api_timeout = %v, want 15m", got)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(p, []byte("[runner]\napi_timeout = \"2m\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil || cfg.Runner.APITimeout.Duration != 2*time.Minute {
		t.Fatalf("Load = %v, %v", cfg.Runner.APITimeout, err)
	}
	if err := os.WriteFile(p, []byte("[runner]\napi_timeout = \"0s\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "runner.api_timeout") {
		t.Fatalf("Load err = %v, want runner.api_timeout", err)
	}
}

func TestConfigStatusDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Status != "" || cfg.StatusInterval.Duration != 2*time.Minute || cfg.CIFix {
		t.Fatalf("status, status_interval, ci_fix = %q, %v, %v; want \"\", 2m, false", cfg.Status, cfg.StatusInterval, cfg.CIFix)
	}
}

func TestConfigStatusLoadsFromConfigFile(t *testing.T) {
	t.Parallel()
	p := filepath.Join(t.TempDir(), "config.toml")
	text := "status = \"x\"\nstatus_interval = \"30s\"\nci_fix = true\n"
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(p)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Status != "x" || cfg.StatusInterval.Duration != 30*time.Second || !cfg.CIFix {
		t.Fatalf("status, status_interval, ci_fix = %q, %v, %v; want x, 30s, true", cfg.Status, cfg.StatusInterval, cfg.CIFix)
	}
}

func TestHostKindTmuxIsAccepted(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[host]\nkind = \"tmux\"\n")
	if err != nil || cfg.Host.Kind != "tmux" {
		t.Fatalf("host.kind = tmux: kind %q, err %v", cfg.Host.Kind, err)
	}
}

func TestUnknownHostKindErrorListsTmux(t *testing.T) {
	t.Parallel()
	_, err := Parse("[host]\nkind = \"screen\"\n")
	if err == nil || !strings.Contains(err.Error(), "host.kind") || !strings.Contains(err.Error(), "tmux") {
		t.Fatalf("err = %v, want a host.kind error listing tmux", err)
	}
}

func TestHostTmuxBinAndKeepFailedDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host.TmuxBin != "tmux" {
		t.Fatalf("host.tmux_bin = %q, want tmux", cfg.Host.TmuxBin)
	}
	if cfg.Host.KeepFailed.Duration != 0 {
		t.Fatalf("host.keep_failed = %v, want 0", cfg.Host.KeepFailed)
	}
}

func TestHostKeepFailedParses(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("[host]\nkeep_failed = \"5m\"\ntmux_bin = \"/opt/tmux\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host.KeepFailed.Duration != 5*time.Minute || cfg.Host.TmuxBin != "/opt/tmux" {
		t.Fatalf("keep_failed = %v, tmux_bin = %q; want 5m, /opt/tmux", cfg.Host.KeepFailed, cfg.Host.TmuxBin)
	}
}

func TestHostKeepFailedInvalidIsRejected(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"soon", "5"} {
		_, err := Parse("[host]\nkeep_failed = \"" + v + "\"\n")
		if err == nil || !strings.Contains(err.Error(), "host.keep_failed") {
			t.Errorf("keep_failed = %q: err = %v, want a host.keep_failed error", v, err)
		}
	}
}

func TestHostKeepFailedNegativeIsRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("[host]\nkeep_failed = \"-1m\"\n")
	if err == nil || !strings.Contains(err.Error(), "host.keep_failed must be >= 0") {
		t.Fatalf("keep_failed = -1m: err = %v, want a host.keep_failed >= 0 error", err)
	}
}

func TestDefaultTOMLDocumentsHostKeys(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"tmux", "# tmux_bin = \"tmux\"", "# keep_failed = \"0s\""} {
		if !strings.Contains(DefaultTOML, s) {
			t.Errorf("DefaultTOML lacks %q", s)
		}
	}
}

func TestConfigStatusIntervalMustBePositive(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"0s", "-1m"} {
		p := filepath.Join(t.TempDir(), "config.toml")
		if err := os.WriteFile(p, []byte(`status_interval = "`+v+`"`), 0o644); err != nil {
			t.Fatal(err)
		}
		_, err := Load(p)
		if err == nil || !strings.Contains(err.Error(), "status_interval") {
			t.Errorf("status_interval = %s: Load err = %v, want a status_interval error", v, err)
		}
	}
}

// runnerCfgLoad writes text to a config file in a temporary directory and loads it.
func runnerCfgLoad(t *testing.T, text string) (Config, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return Load(path)
}

func TestRunnerPerRoleWithOpencodeModelAndPrices(t *testing.T) {
	t.Parallel()
	cfg, err := runnerCfgLoad(t, `
[runner.roles]
planner = "opencode"

[runner.opencode.models]
planner = "opencode/glm-5.3"

[prices."opencode/glm-5.3"]
input = 1.5
output = 6.0
`)
	if err != nil {
		t.Fatal(err)
	}
	for role, want := range map[string]string{"planner": "opencode", "implementer": "claude",
		"verifier": "claude", "resolver": "claude"} {
		if got := cfg.Runner.KindFor(role); got != want {
			t.Errorf("KindFor(%q) = %q, want %q", role, got, want)
		}
	}
	if got := cfg.Runner.Opencode; got.Bin != "opencode" || got.Models["planner"] != "opencode/glm-5.3" {
		t.Errorf("opencode = %+v", got)
	}
	if r, ok := price.Lookup("opencode/glm-5.3", cfg.Prices); !ok || r.Input != 1.5 || r.Output != 6 {
		t.Errorf("price = %+v, %v", r, ok)
	}
}

func TestRunnerDefaultsWithoutRoles(t *testing.T) {
	t.Parallel()
	cfg, err := runnerCfgLoad(t, "[runner]\nclaude_bin = \"claude\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.Runner, Default().Runner) {
		t.Fatalf("runner = %+v, want %+v", cfg.Runner, Default().Runner)
	}
	if cfg.Runner.Kind != "claude" || cfg.Runner.Opencode.Bin != "opencode" {
		t.Fatalf("runner = %+v", cfg.Runner)
	}
	for _, role := range RunnerRoles {
		if got := cfg.Runner.KindFor(role); got != "claude" {
			t.Errorf("KindFor(%q) = %q, want claude", role, got)
		}
	}
}

func TestRunnerOpencodeKindWithModelsForEveryRole(t *testing.T) {
	t.Parallel()
	text := "[runner]\nkind = \"opencode\"\n[runner.opencode]\nbin = \"/opt/opencode\"\n[runner.opencode.models]\n"
	for _, role := range RunnerRoles {
		text += role + " = \"openrouter/vendor/model\"\n"
	}
	cfg, err := runnerCfgLoad(t, text)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runner.KindFor("verifier") != "opencode" || cfg.Runner.Opencode.Bin != "/opt/opencode" {
		t.Fatalf("runner = %+v", cfg.Runner)
	}
}

func TestOpencodeDataDirLoadsFromConfigFile(t *testing.T) {
	t.Parallel()
	cfg, err := runnerCfgLoad(t, "[runner.opencode]\ndata_dir = \"/x\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Runner.Opencode.DataDir != "/x" {
		t.Fatalf("Runner.Opencode.DataDir = %q, want /x", cfg.Runner.Opencode.DataDir)
	}
}

func TestOpencodeDataDirDefaultsToEmpty(t *testing.T) {
	t.Parallel()
	if got := Default().Runner.Opencode.DataDir; got != "" {
		t.Fatalf("default runner.opencode.data_dir = %q, want empty", got)
	}
	cfg, err := Parse("")
	if err != nil || cfg.Runner.Opencode.DataDir != "" {
		t.Fatalf("empty file: data_dir = %q, err %v; want empty", cfg.Runner.Opencode.DataDir, err)
	}
}

func TestOpencodeDataDirRelativePathIsRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("[runner.opencode]\ndata_dir = \"relative/dir\"\n")
	if err == nil || !strings.Contains(err.Error(), "runner.opencode.data_dir") || !strings.Contains(err.Error(), `"relative/dir"`) {
		t.Fatalf("err = %v, want a runner.opencode.data_dir error naming the value", err)
	}
}

func TestRunnerInvalidConfigNamesKey(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct{ text, want string }{
		"unknown role":         {"[runner.roles]\nreviewer = \"claude\"\n", "runner.roles.reviewer"},
		"unknown kind":         {"[runner]\nkind = \"bogus\"\n", "runner.kind"},
		"unknown role kind":    {"[runner.roles]\nverifier = \"bogus\"\n", "runner.roles.verifier"},
		"role without model":   {"[runner.roles]\nverifier = \"opencode\"\n", "runner.opencode.models.verifier"},
		"kind without model":   {"[runner]\nkind = \"opencode\"\n", "runner.opencode.models.resolver"},
		"model without slash":  {"[runner.opencode.models]\nplanner = \"glm-5.3\"\n", "runner.opencode.models.planner"},
		"model without name":   {"[runner.opencode.models]\nplanner = \"opencode/\"\n", "runner.opencode.models.planner"},
		"unknown model key":    {"[runner.opencode.models]\nreviewer = \"a/b\"\n", "runner.opencode.models.reviewer"},
		"fake role, no script": {"[runner.roles]\nverifier = \"fake\"\n", "runner.fake_script"},
		"empty opencode bin": {"[runner.roles]\nplanner = \"opencode\"\n[runner.opencode]\nbin = \"\"\n[runner.opencode.models]\nplanner = \"a/b\"\n",
			"runner.opencode.bin"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := runnerCfgLoad(t, tc.text); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to name %s", err, tc.want)
			}
		})
	}
}

func TestTestReportsDefaultEmptyAndValidated(t *testing.T) {
	t.Parallel()
	if got := Default().TestReports; len(got) != 0 {
		t.Errorf("Default().TestReports = %q, want empty", got)
	}
	if got := Default().BuildOutputs; len(got) != 0 {
		t.Errorf("Default().BuildOutputs = %q, want empty", got)
	}
	if !strings.Contains(DefaultTOML, "# test_reports = []") || !strings.Contains(DefaultTOML, "# build_outputs = []") {
		t.Error("DefaultTOML does not document test_reports and build_outputs")
	}
	cfg, err := Parse(`test_reports = ["**/build/test-results/**/TEST-*.xml"]` + "\n" + `build_outputs = ["build/", ".gradle/"]`)
	if err != nil {
		t.Fatalf("valid entries rejected: %v", err)
	}
	if len(cfg.TestReports) != 1 || len(cfg.BuildOutputs) != 2 {
		t.Errorf("TestReports = %q, BuildOutputs = %q", cfg.TestReports, cfg.BuildOutputs)
	}
	tests := []struct{ name, toml, want string }{
		{"absolute", `test_reports = ["/abs"]`, `test_reports: "/abs" is absolute`},
		{"dotdot", `test_reports = ["../x"]`, `test_reports: "../x" has a ".." segment`},
		{"inner dotdot", `test_reports = ["a/../../x"]`, `test_reports: "a/../../x" has a ".." segment`},
		{"empty", `test_reports = [""]`, "test_reports: empty entry"},
		{"build outputs absolute", `build_outputs = ["/build"]`, `build_outputs: "/build" is absolute`},
		{"build outputs dotdot", `build_outputs = [".."]`, `build_outputs: ".." has a ".." segment`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(tt.toml); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`test_reports = ["/abs"]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "test_reports") {
		t.Fatalf("Load err = %v, want one naming test_reports", err)
	}
}

func TestToolchainKeysAbsentLoadEmpty(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NarrowCheck != "" || cfg.VerifyHint != "" || cfg.Rerun != nil || len(cfg.BroadChecks) != 0 ||
		len(cfg.CoveringChecks) != 0 || len(cfg.SkipPatterns) != 0 || len(cfg.GateEnv) != 0 ||
		len(cfg.DoctorCmds) != 0 || len(cfg.IgnoredPaths) != 0 {
		t.Fatalf("toolchain keys not empty by default: %+v", cfg)
	}
}

func TestToolchainKeysLoad(t *testing.T) {
	t.Parallel()
	text := `
narrow_check = "go test ./pkg/..."
verify_hint = "run the changed tests"
broad_checks = [{ pattern = "^make check", except = "-run" }]
covering_checks = [{ pattern = '^go test \./\.\.\.' }]
rerun = { match = '^go test (?P<args>.*)', except = "-race", cmd = "go test -run '{tests}' {args}" }
gate_env = ["CGO_ENABLED=0", "EMPTY="]
doctor_cmds = ["go version"]
ignored_paths = ["out/"]
env_allow = ["GOPROXY"]
test_reports = ["reports/*.xml"]

[[skip_patterns]]
files = ["*_test.go"]
pattern = '\bt\.Skip(f|Now)?\('
comments = ["//"]
declarations = ['^func (?P<method>Test\w*)\(']
not_methods = ["TestMain"]
next_declaration = true
`
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.NarrowCheck != "go test ./pkg/..." || cfg.VerifyHint != "run the changed tests" {
		t.Errorf("narrow_check = %q, verify_hint = %q", cfg.NarrowCheck, cfg.VerifyHint)
	}
	if !reflect.DeepEqual(cfg.GateEnv, []string{"CGO_ENABLED=0", "EMPTY="}) || !reflect.DeepEqual(cfg.DoctorCmds, []string{"go version"}) ||
		!reflect.DeepEqual(cfg.IgnoredPaths, []string{"out/"}) || !reflect.DeepEqual(cfg.EnvAllow, []string{"GOPROXY"}) ||
		!reflect.DeepEqual(cfg.TestReports, []string{"reports/*.xml"}) {
		t.Errorf("lists = %q %q %q %q %q", cfg.GateEnv, cfg.DoctorCmds, cfg.IgnoredPaths, cfg.EnvAllow, cfg.TestReports)
	}
	if len(cfg.BroadChecks) != 1 || !cfg.BroadChecks[0].Matches("make check GOTESTFLAGS=1") || cfg.BroadChecks[0].Matches("make check -run X") {
		t.Errorf("broad_checks = %+v", cfg.BroadChecks)
	}
	if len(cfg.CoveringChecks) != 1 || !cfg.CoveringChecks[0].Matches("go test ./...") || cfg.CoveringChecks[0].Matches("go test ./x") {
		t.Errorf("covering_checks = %+v", cfg.CoveringChecks)
	}
	r := cfg.Rerun
	if r == nil || r.Cmd != "go test -run '{tests}' {args}" || r.MatchRegexp() == nil || r.ExceptRegexp() == nil {
		t.Fatalf("rerun = %+v", r)
	}
	if m := r.MatchRegexp().FindStringSubmatch("go test -count=1 ./x"); m == nil || m[r.MatchRegexp().SubexpIndex("args")] != "-count=1 ./x" {
		t.Errorf("rerun.match submatch = %q", m)
	}
	if len(cfg.SkipPatterns) != 1 {
		t.Fatalf("skip_patterns = %+v", cfg.SkipPatterns)
	}
	s := cfg.SkipPatterns[0]
	if !reflect.DeepEqual(s.Files, []string{"*_test.go"}) || !reflect.DeepEqual(s.Comments, []string{"//"}) ||
		!reflect.DeepEqual(s.NotMethods, []string{"TestMain"}) || !s.NextDeclaration {
		t.Errorf("skip_patterns[0] = %+v", s)
	}
	if !s.PatternRegexp().MatchString(`t.Skip("flaky")`) {
		t.Error("skip pattern does not match t.Skip")
	}
	decls := s.DeclarationRegexps()
	if len(decls) != 1 || decls[0].FindStringSubmatch("func TestX(t *testing.T) {")[decls[0].SubexpIndex("method")] != "TestX" {
		t.Errorf("declarations = %v", decls)
	}
}

func TestToolchainKeysCheckRuleMatchesRespectsExcept(t *testing.T) {
	t.Parallel()
	tests := []struct {
		rule CheckRule
		cmd  string
		want bool
	}{
		{CheckRule{Pattern: "^go test"}, "go test ./...", true},
		{CheckRule{Pattern: "^go test"}, "go vet ./...", false},
		{CheckRule{Pattern: "^go test", Except: "-run"}, "go test ./...", true},
		{CheckRule{Pattern: "^go test", Except: "-run"}, "go test -run X ./...", false},
		{CheckRule{Pattern: "("}, "(", false},
	}
	for _, tt := range tests {
		if got := tt.rule.Matches(tt.cmd); got != tt.want {
			t.Errorf("%+v.Matches(%q) = %v, want %v", tt.rule, tt.cmd, got, tt.want)
		}
	}
	cfg, err := Parse(`covering_checks = [{ pattern = "^go test", except = "-run" }]`)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.CoveringChecks[0].Matches("go test ./...") || cfg.CoveringChecks[0].Matches("go test -run X") {
		t.Errorf("loaded rule ignores except: %+v", cfg.CoveringChecks[0])
	}
}

func TestToolchainKeysRejectBadRegexp(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"broad pattern", `broad_checks = [{ pattern = "(" }]`, `broad_checks[0].pattern: "(" is not a valid regexp`},
		{"broad except", `broad_checks = [{ pattern = "x", except = "[" }]`, `broad_checks[0].except: "[" is not a valid regexp`},
		{"covering pattern", `covering_checks = [{ pattern = "a" }, { pattern = "(" }]`, `covering_checks[1].pattern: "(" is not a valid regexp`},
		{"rerun match", `rerun = { match = "(", cmd = "x" }`, `rerun.match: "(" is not a valid regexp`},
		{"rerun except", `rerun = { match = "(?P<args>.*)", except = "(", cmd = "x" }`, `rerun.except: "(" is not a valid regexp`},
		{"skip pattern", `skip_patterns = [{ pattern = "(" }]`, `skip_patterns[0].pattern: "(" is not a valid regexp`},
		{"skip declaration", `skip_patterns = [{ pattern = "x", declarations = ["("] }]`, `skip_patterns[0].declarations[0]: "(" is not a valid regexp`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			_, err := Parse(tt.toml)
			if err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "fix it") {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestToolchainKeysRejectBadRerun(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"no args group", `rerun = { match = "^go test (.*)", cmd = "x" }`, `rerun.match: "^go test (.*)" has no named group "args"; add one`},
		{"empty cmd", `rerun = { match = "(?P<args>.*)" }`, "rerun.cmd must not be empty when rerun is set"},
		{"declaration without group", `skip_patterns = [{ pattern = "x", declarations = ["^func"] }]`, `has no named group "class" or "method"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(tt.toml); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestToolchainKeysRejectBadGateEnv(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"no equals", `gate_env = ["CGO_ENABLED"]`, `gate_env: "CGO_ENABLED" is not NAME=VALUE; write it as e.g. "CGO_ENABLED=value"`},
		{"bad name", `gate_env = ["1X=2"]`, `gate_env: "1X=2" has an invalid variable name "1X"`},
		{"empty name", `gate_env = ["=v"]`, `gate_env: "=v" has an invalid variable name ""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(tt.toml); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestToolchainKeysDefaultTextParses(t *testing.T) {
	t.Parallel()
	text := RenderDefaultTOML("trunk")
	cfg, err := Parse(text)
	if err != nil {
		t.Fatalf("rendered default does not parse: %v", err)
	}
	if cfg.NarrowCheck != "" || cfg.VerifyHint != "" || cfg.Rerun != nil || cfg.BroadChecks != nil ||
		cfg.CoveringChecks != nil || cfg.SkipPatterns != nil || cfg.GateEnv != nil || cfg.DoctorCmds != nil || cfg.IgnoredPaths != nil {
		t.Fatalf("rendered default enables a toolchain key: %+v", cfg)
	}
	if strings.Contains(text, ".gradle/") {
		t.Error("build_outputs comment still has the Gradle example")
	}
	// Every commented example is valid when uncommented.
	var lines []string
	for _, key := range []string{"narrow_check", "verify_hint", "broad_checks", "covering_checks", "rerun", "skip_patterns", "gate_env", "agent_env", "gate_max_load", "gate_load_wait", "doctor_cmds", "ignored_paths"} {
		prefix := "# " + key + " = "
		i := strings.Index(text, prefix)
		if i < 0 {
			t.Fatalf("rendered default does not document %s", key)
		}
		line := text[i+2:]
		line = line[:strings.Index(line, "\n")]
		if key == "skip_patterns" {
			line = key + " = " + strings.TrimPrefix(strings.SplitN(text[i:], "\n", 3)[1], "#   ")
		} else if e := strings.Index(line, " e.g. "); e >= 0 {
			line = key + " = " + line[e+len(" e.g. "):]
		} else {
			line = line[:strings.Index(line, "#")]
		}
		lines = append(lines, line)
	}
	cfg, err = Parse(strings.Join(lines, "\n"))
	if err != nil {
		t.Fatalf("uncommented examples do not parse: %v\n%s", err, strings.Join(lines, "\n"))
	}
	if cfg.Rerun == nil || len(cfg.SkipPatterns) != 1 || len(cfg.BroadChecks) != 1 || len(cfg.GateEnv) != 1 {
		t.Errorf("examples = %+v", cfg)
	}
}

func TestWatchAfterRunDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WatchAfterRun || cfg.WatchInterval.Duration != time.Minute {
		t.Fatalf("watch_after_run, watch_interval = %v, %v; want true, 1m", cfg.WatchAfterRun, cfg.WatchInterval)
	}
	cfg, err = Parse("watch_after_run = false\nwatch_interval = \"10s\"\n")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.WatchAfterRun || cfg.WatchInterval.Duration != 10*time.Second {
		t.Fatalf("watch_after_run, watch_interval = %v, %v; want false, 10s", cfg.WatchAfterRun, cfg.WatchInterval)
	}
	for _, s := range []string{"# watch_after_run = true", `# watch_interval = "1m"`} {
		if !strings.Contains(DefaultTOML, s) {
			t.Errorf("DefaultTOML lacks %q", s)
		}
	}
}

func TestWatchIntervalTooShortRejected(t *testing.T) {
	t.Parallel()
	for _, v := range []string{"9s", "0s", "-1m"} {
		_, err := Parse(`watch_interval = "` + v + `"`)
		if err == nil || !strings.Contains(err.Error(), "watch_interval must be at least 10s") {
			t.Errorf("watch_interval = %s: err = %v, want a watch_interval at least 10s error", v, err)
		}
	}
}

func TestAgentEnvLoadsAndDefaultsToNone(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.AgentEnv) != 0 {
		t.Fatalf("agent_env by default = %q, want none", cfg.AgentEnv)
	}
	cfg, err = Parse(`agent_env = ["GOFLAGS=-p=2", "EMPTY="]`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.AgentEnv, []string{"GOFLAGS=-p=2", "EMPTY="}) {
		t.Fatalf("agent_env = %q", cfg.AgentEnv)
	}
}

func TestAgentEnvRejectsBadEntries(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, toml, want string }{
		{"no equals", `agent_env = ["GOFLAGS"]`, `agent_env: "GOFLAGS" is not NAME=VALUE; write it as e.g. "GOFLAGS=value"`},
		{"bad name", `agent_env = ["1X=2"]`, `agent_env: "1X=2" has an invalid variable name "1X"`},
		{"empty name", `agent_env = ["=v"]`, `agent_env: "=v" has an invalid variable name ""`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if _, err := Parse(tt.toml); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestGateMaxLoadUnsetResolvesToTwiceTheCPUs(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GateMaxLoad != nil {
		t.Fatalf("gate_max_load by default = %v, want unset", *cfg.GateMaxLoad)
	}
	if got := cfg.MaxLoad(4); got != 8 {
		t.Fatalf("MaxLoad(4) unset = %v, want 8", got)
	}
}

func TestGateMaxLoadExplicitValues(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("gate_max_load = 0")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MaxLoad(4); got != 0 {
		t.Fatalf("MaxLoad(4) with gate_max_load = 0 = %v, want 0 (disabled)", got)
	}
	cfg, err = Parse("gate_max_load = 3.5")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MaxLoad(4); got != 3.5 {
		t.Fatalf("MaxLoad(4) with gate_max_load = 3.5 = %v, want 3.5", got)
	}
	cfg, err = Parse("gate_max_load = 6")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.MaxLoad(4); got != 6 {
		t.Fatalf("MaxLoad(4) with gate_max_load = 6 = %v, want 6", got)
	}
}

func TestGateMaxLoadNegativeIsRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse("gate_max_load = -1")
	if err == nil || !strings.Contains(err.Error(), "gate_max_load must be >= 0") {
		t.Fatalf("err = %v, want a gate_max_load must be >= 0 error", err)
	}
}

func TestGateLoadWaitDefaultsToFiveMinutesAndLoads(t *testing.T) {
	t.Parallel()
	cfg, err := Parse("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GateLoadWait.Duration != 5*time.Minute {
		t.Fatalf("gate_load_wait by default = %v, want 5m", cfg.GateLoadWait)
	}
	cfg, err = Parse(`gate_load_wait = "90s"`)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GateLoadWait.Duration != 90*time.Second {
		t.Fatalf("gate_load_wait = %v, want 90s", cfg.GateLoadWait)
	}
}

func TestGateLoadWaitNegativeIsRejected(t *testing.T) {
	t.Parallel()
	_, err := Parse(`gate_load_wait = "-1s"`)
	if err == nil || !strings.Contains(err.Error(), "gate_load_wait must be >= 0") {
		t.Fatalf("err = %v, want a gate_load_wait must be >= 0 error", err)
	}
}
