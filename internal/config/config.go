// Package config loads and validates a project's .mill/config.toml.
package config

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/price"
)

// ErrUnknownKeys is wrapped by the error Parse returns for keys the config does not define.
var ErrUnknownKeys = errors.New("unknown config keys")

// Config is the project configuration. Every field has a default (see Default).
type Config struct {
	// CheckCmd is the project gate, run with `sh -c` in a task's worktree. Empty means
	// every gate fails (P3: a gate with no checks is not a pass).
	CheckCmd    string `toml:"check_cmd"`
	BaseBranch  string `toml:"base_branch"`
	Remote      string `toml:"remote"`
	MaxParallel int    `toml:"max_parallel"`
	// MaxParallelGates bounds the gates running at the same time across every mill
	// process on the repository.
	MaxParallelGates int `toml:"max_parallel_gates"`
	// MaxInFlight caps the tasks started and not yet finished, whether they run an agent or
	// sit in a gate; unset means MaxParallel + MaxParallelGates. It must be >= MaxParallel.
	MaxInFlight int `toml:"max_in_flight"`
	MaxAttempts int `toml:"max_attempts"`
	// GCRetentionDays is how many days `mill gc` keeps run logs and gate results of
	// settled work.
	GCRetentionDays int `toml:"gc_retention_days"`
	// OwnsPolicy says what happens to changes outside a task's owns: "warn", "enforce" or "off".
	OwnsPolicy string `toml:"owns_policy"`
	// CleanOnLand says what sync removes when a task lands: "all" (worktree, local branch
	// and remote review branch), "local" (worktree and local branch) or "off".
	CleanOnLand string `toml:"clean_on_land"`
	// Publish says whether verified tasks are published as draft PRs at once ("auto") or
	// wait for `mill review approve` ("manual").
	Publish string `toml:"publish"`
	// PublishStacked says when a verified, approved task whose parent is published but not
	// landed is published: true publishes it stacked on the parent's review branch (the old
	// behaviour); false, the default, waits until all its dependencies have landed and then
	// publishes it onto the base branch.
	PublishStacked bool `toml:"publish_stacked"`
	// ForgeWorkflowPush says whether the forge token can push workflow files under
	// .github/workflows/: "yes", "no", or "unknown" (the default, when the key is absent).
	// Anything but "unknown" is a fact the operator declares; "unknown" makes plan approve,
	// plan show and doctor warn.
	ForgeWorkflowPush string `toml:"forge_workflow_push"`
	// CommitMessage is the Go text/template of a published commit's message, executed on
	// MessageData; mill appends the Mill-* trailers after it. Empty means DefaultCommitMessage.
	CommitMessage string `toml:"commit_message"`
	// PRDescription is the Go text/template of the description handed to the publish hooks,
	// executed on MessageData. Empty means DefaultPRDescription.
	PRDescription string `toml:"pr_description"`
	// WorktreeRoot holds task worktrees, outside the repository so that workers never
	// write inside it. "" means ~/.cache/mill/worktrees.
	WorktreeRoot string `toml:"worktree_root"`
	// GateTimeout bounds each gate command.
	GateTimeout Duration `toml:"gate_timeout"`
	// GateRerun re-runs the failed gate commands once; if they all pass then, the gate
	// passes and the verifier is told which commands were flaky. Always GateRerun (the
	// constant); not a file setting.
	GateRerun bool `toml:"-"`
	// GateCheckBase runs the commands that still fail on the task's starting point, so a
	// check that is already broken there blocks the task instead of becoming a finding.
	// Always GateCheckBase (the constant); not a file setting.
	GateCheckBase bool `toml:"-"`
	// GateNice runs gate commands under `nice -n GateNice` so they yield the CPU to
	// interactive work. 0 disables it.
	GateNice int `toml:"gate_nice"`
	// MergeCheckCmd is run with `sh -c` in a throwaway worktree that merges a just-verified
	// task with its verified, unlanded siblings that touch the same directories. A failure
	// sends the task back to pending. Empty means the check is off.
	MergeCheckCmd string `toml:"merge_check_cmd"`
	// MergeCheckTaskChecks makes the merge check also run the task checks of the newly
	// verified task and of the siblings merged with it, after MergeCheckCmd. With it, the
	// merge check runs even when MergeCheckCmd is empty.
	MergeCheckTaskChecks bool `toml:"merge_check_task_checks"`
	// MergeCheckInterval is the time between checks for merged tasks (merge detection, as
	// `mill sync` does: has a published PR or branch been merged?). Always
	// MergeCheckInterval (the constant); not a file setting. It is unrelated to merge_check_cmd.
	MergeCheckInterval Duration `toml:"-"`
	// NeedsBranches lists glob patterns (path.Match syntax) of branch names. Open PRs whose
	// branch matches one of them (PRs opened outside a goal, such as progress/*) are listed
	// in Needs you as notes PRs to merge. An explicit empty list turns that listing off.
	NeedsBranches []string `toml:"needs_branches"`
	// ImplementerRunsCheck tells implementer, fixer and resolver agents to run check_cmd
	// themselves before they finish. When false, mill runs check_cmd only in the gate and
	// the agents run the task's checks and the tests of the packages they changed.
	ImplementerRunsCheck bool `toml:"implementer_runs_check"`
	// EnvAllow lists extra environment variables passed to workers and gate commands, on top
	// of the built-in allowlist (SE3).
	EnvAllow []string `toml:"env_allow"`
	// TestReports lists the report files mill reads after each gate command: globs relative
	// to the worktree, where ** matches any number of directories. Empty means none.
	TestReports []string `toml:"test_reports"`
	// NarrowCheck is the command agents run to check only what they changed. Empty means none.
	NarrowCheck string `toml:"narrow_check"`
	// VerifyHint tells the verifier how to verify the project's changes. Empty means none.
	VerifyHint string `toml:"verify_hint"`
	// BroadChecks match commands that check the whole project. Empty means none.
	BroadChecks []CheckRule `toml:"broad_checks"`
	// CoveringChecks match commands that cover the task's checks. Empty means none.
	CoveringChecks []CheckRule `toml:"covering_checks"`
	// Rerun says how to re-run only the failed tests of a gate command. Nil means off.
	Rerun *RerunRule `toml:"rerun"`
	// SkipPatterns find tests that are skipped in the changed files. Empty means none.
	SkipPatterns []SkipPattern `toml:"skip_patterns"`
	// GateEnv lists NAME=VALUE entries set for gate commands. Empty means none.
	GateEnv []string `toml:"gate_env"`
	// AgentEnv lists NAME=VALUE entries set for implementer, verifier and fixer processes.
	// Empty means none.
	AgentEnv []string `toml:"agent_env"`
	// GateMaxLoad is the load average above which mill holds back a new gate command. Nil
	// means unset (2 x CPU count, see MaxLoad); 0 disables the check.
	GateMaxLoad *float64 `toml:"gate_max_load"`
	// GateLoadWait bounds how long a gate waits for the load to drop below GateMaxLoad.
	// Always GateLoadWait (the constant); not a file setting.
	GateLoadWait Duration `toml:"-"`
	// SpareProcesses lists regexps of the command lines of processes a gate command may leave
	// running, such as a build daemon: the gate neither kills nor reports them. Empty means none.
	SpareProcesses []string `toml:"spare_processes"`
	// DoctorCmds lists commands `mill doctor` runs to check the toolchain. Empty means none.
	DoctorCmds []string `toml:"doctor_cmds"`
	// IgnoredPaths lists worktree paths mill ignores. Empty means none.
	IgnoredPaths []string `toml:"ignored_paths"`
	// BuildOutputs lists worktree paths that the owns check, gate reuse and the
	// unchanged-worktree check ignore. Empty means none.
	BuildOutputs []string `toml:"build_outputs"`
	// OnPublish is a shell command run with `sh -c` when a task's branch is published. Empty
	// means no hook.
	OnPublish string `toml:"on_publish"`
	// OnUpdate is a shell command run with `sh -c` when a task's review is updated. Empty
	// means no hook.
	OnUpdate string `toml:"on_update"`
	// OnEvent is a shell command run with `sh -c` when a task is blocked, fails, is verified
	// or lands, and when an item needs the operator. Empty means no hook.
	OnEvent string `toml:"on_event"`
	// HookEnv lists extra environment variables passed to hook commands, on top of the
	// built-in allowlist. Each name must be a valid environment variable name.
	HookEnv []string `toml:"hook_env"`
	// HookTimeout bounds each hook command.
	HookTimeout Duration `toml:"hook_timeout"`
	// Status is a shell command run with `sh -c` to read a published task's review status;
	// it prints a mill/status@1 JSON document on stdout. Empty means no status hook.
	Status string `toml:"status"`
	// StatusInterval is how often the status hook runs for a published task.
	StatusInterval Duration `toml:"status_interval"`
	// CIProbeTimeout bounds how long `review approve --ci-probe` waits for CI on the probe
	// branch to report success or failure.
	CIProbeTimeout Duration `toml:"ci_probe_timeout"`
	// CIStartGrace is how long after a push mill waits for the forge to report any CI status
	// before it reports "no CI run since the push".
	CIStartGrace Duration `toml:"ci_start_grace"`
	// CIReachCmd is a shell command run with `sh -c` at a published head; it prints, one per
	// line, the packages or paths the change reaches (./... for everything), reading the changed
	// paths from the file named by MILL_GATE_CHANGED_FILES. Empty means mill cannot tell.
	CIReachCmd string `toml:"ci_reach_cmd"`
	// CIFix lets mill act on failing review checks reported by the status hook.
	CIFix bool `toml:"ci_fix"`
	// WatchAfterRun keeps `mill run` running as a keeper after its work, until every
	// published goal of the repository has landed.
	WatchAfterRun bool `toml:"watch_after_run"`
	// WatchInterval is the time between keeper passes while `mill run` watches the goals.
	// Always WatchInterval (the constant); not a file setting.
	WatchInterval Duration `toml:"-"`
	// AutoWatch lets `mill tui` start `mill run` in the repository when a goal has
	// published or verified tasks and no run holds the run lock; false leaves it to the operator (k).
	AutoWatch bool `toml:"auto_watch"`
	// RestartAtLogin lets `mill run` on macOS install a launchd agent that restarts it with
	// its unfinished goals at login, and remove the agent once those goals have landed.
	RestartAtLogin bool `toml:"restart_at_login"`
	// AutoApproveFlakyFix lets mill approve a flaky-fix draft it created itself, when the plan
	// is unedited, every task is size S and the estimated maximum cost is within the S budget.
	AutoApproveFlakyFix bool `toml:"auto_approve_flaky_fix"`
	// BatteryMode says that on battery power mill runs one agent and one gate at a time.
	BatteryMode bool `toml:"battery_mode"`
	// BatteryMinLevel is the battery charge percent below which no new agent or gate starts.
	// 0 turns the floor off.
	BatteryMinLevel int `toml:"battery_min_level"`
	// RestackGate says what gates a restacked task before it is pushed: "local" (mill runs
	// the gate) or "ci" (the review's checks, read through the status hook). "ci" without a
	// status hook falls back to "local"; see RestackGateCI.
	RestackGate string       `toml:"restack_gate"`
	Runner      RunnerConfig `toml:"runner"`
	Host        HostConfig   `toml:"host"`
	// Sizes is the legacy size -> model mapping, used only when the file has no [models].
	Sizes map[string]Size `toml:"sizes"`
	// Models maps a task's size and complexity to a model: size -> complexity -> model.
	// Nil means the mapping comes from Sizes (legacy fallback).
	Models map[string]map[string]string `toml:"models"`
	// ModelTiers orders model families from cheapest to strongest. A model belongs to the
	// first tier whose name it contains; escalation moves up this list.
	ModelTiers []string    `toml:"model_tiers"`
	Roles      RolesConfig `toml:"roles"`
	Budget     Budget      `toml:"budget"`
	// Prices overrides the built-in token prices (USD per million tokens), keyed by model
	// alias or id. Used to estimate the cost of runs that end without a result.
	Prices map[string]price.Rates `toml:"prices"`

	spareProcesses []*regexp.Regexp // SpareProcesses compiled at load
	warnings       []string         // removed keys the file sets to their fixed value
}

// Warnings returns one message per removed key the loaded file still sets to the value mill
// now always uses. Such a file loads; the key should be deleted.
func (c Config) Warnings() []string { return slices.Clone(c.warnings) }

// SpareProcessRegexps returns the compiled SpareProcesses; an entry that does not compile is
// left out.
func (c Config) SpareProcessRegexps() []*regexp.Regexp {
	if len(c.spareProcesses) == len(c.SpareProcesses) {
		return c.spareProcesses
	}
	out := []*regexp.Regexp{}
	for _, p := range c.SpareProcesses {
		if re := compiled(nil, p); re != nil {
			out = append(out, re)
		}
	}
	return out
}

// CheckRule matches a command by regexp: Pattern must match and Except, when set, must not.
type CheckRule struct {
	Pattern string `toml:"pattern"`
	Except  string `toml:"except"`

	pattern, except *regexp.Regexp // compiled at load
}

// Matches reports whether cmd matches Pattern and Except is empty or does not match it. A rule
// whose regexps do not compile matches nothing.
func (r CheckRule) Matches(cmd string) bool {
	p := compiled(r.pattern, r.Pattern)
	if p == nil || !p.MatchString(cmd) {
		return false
	}
	if r.Except == "" {
		return true
	}
	e := compiled(r.except, r.Except)
	return e != nil && !e.MatchString(cmd)
}

// RerunRule says how to re-run only the failed tests of a gate command.
type RerunRule struct {
	// Match is a regexp with a named group "args" matched against the gate command.
	Match string `toml:"match"`
	// Except, when set, is a regexp of commands not to re-run this way.
	Except string `toml:"except"`
	// Cmd is the re-run command, a template with the placeholders {tests} and {args}.
	Cmd string `toml:"cmd"`
	// Test, when set, is a per-test template with the placeholder {test}, e.g. "--tests '{test}'".
	// It lets a narrowed rerun be built for commands Match does not cover, such as make check.
	Test string `toml:"test"`
	// Module, when set, is a per-module template with the placeholder {module}, e.g. ":{module}:test".
	Module string `toml:"module"`
	// Stress, when set, is a command template with the placeholder {tests} that runs the named
	// tests while the machine is overloaded, e.g. "make stress TESTS={tests} PKGS='{args}'".
	// Gate re-runs do not use it.
	Stress string `toml:"stress"`

	match, except *regexp.Regexp // compiled at load
}

// MatchRegexp returns the compiled Match, or nil when it does not compile.
func (r RerunRule) MatchRegexp() *regexp.Regexp { return compiled(r.match, r.Match) }

// ExceptRegexp returns the compiled Except, or nil when Except is empty or does not compile.
func (r RerunRule) ExceptRegexp() *regexp.Regexp {
	if r.Except == "" {
		return nil
	}
	return compiled(r.except, r.Except)
}

// SkipPattern finds skipped tests in files.
type SkipPattern struct {
	// Files are git pathspec globs such as "*_test.go" or "*/src/test/*.java".
	Files []string `toml:"files"`
	// Pattern is a regexp marking a skip; the reason is the string literal right after the match.
	Pattern string `toml:"pattern"`
	// Comments are line prefixes that mark comment lines to ignore.
	Comments []string `toml:"comments"`
	// Declarations are regexps with named groups class and/or method.
	Declarations []string `toml:"declarations"`
	// NotMethods are names a declaration's method group may capture that are not test methods.
	NotMethods []string `toml:"not_methods"`
	// NextDeclaration attributes a skip on a line without a declaration to the next
	// declaration, as for annotations.
	NextDeclaration bool `toml:"next_declaration"`

	pattern      *regexp.Regexp   // compiled at load
	declarations []*regexp.Regexp // compiled at load
}

// PatternRegexp returns the compiled Pattern, or nil when it does not compile.
func (s SkipPattern) PatternRegexp() *regexp.Regexp { return compiled(s.pattern, s.Pattern) }

// DeclarationRegexps returns the compiled Declarations; an entry that does not compile is nil.
func (s SkipPattern) DeclarationRegexps() []*regexp.Regexp {
	if len(s.declarations) == len(s.Declarations) {
		return s.declarations
	}
	out := make([]*regexp.Regexp, len(s.Declarations))
	for i, d := range s.Declarations {
		out[i] = compiled(nil, d)
	}
	return out
}

// compiled returns re, or src compiled when re is nil (a value built in code rather than
// loaded), or nil when src does not compile.
func compiled(re *regexp.Regexp, src string) *regexp.Regexp {
	if re != nil {
		return re
	}
	re, err := regexp.Compile(src)
	if err != nil {
		return nil
	}
	return re
}

// Duration is a time.Duration written as a string such as "20m" in TOML.
type Duration struct{ time.Duration }

// UnmarshalText implements encoding.TextUnmarshaler.
func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

// MarshalText implements encoding.TextMarshaler.
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// RunnerConfig selects the agent runner.
type RunnerConfig struct {
	Kind           string   `toml:"kind"`            // "claude", "opencode", "codex" or "fake"
	FakeScript     string   `toml:"fake_script"`     // path to a fake-runner script, relative to the repo root
	ClaudeBin      string   `toml:"claude_bin"`      // claude executable, looked up on PATH
	AttemptTimeout Duration `toml:"attempt_timeout"` // bounds one agent run
	APITimeout     Duration `toml:"-"`               // bounds one API request of a claude run (API_TIMEOUT_MS); always APITimeout
	// Roles overrides Kind per role (see RunnerRoles).
	Roles    map[string]string `toml:"roles"`
	Opencode OpencodeConfig    `toml:"opencode"`
	Codex    CodexConfig       `toml:"codex"`
}

// CodexConfig configures the codex runner.
type CodexConfig struct {
	Bin string `toml:"codex_bin"` // codex executable, looked up on PATH
	// Sandbox is codex's sandbox mode: "workspace-write" or "danger-full-access".
	Sandbox string `toml:"sandbox"`
	// AddDirs lists extra writable directories. nil (unset) means the machine default,
	// resolved by the CLI; an explicit empty list means none.
	AddDirs *[]string `toml:"add_dirs"`
	// Models maps a role to its model slug, as listed by `codex debug models`.
	Models map[string]string `toml:"models"`
}

// AddDirsSet returns the add_dirs list and whether it was set explicitly. An explicit
// empty list returns (empty, true); unset returns (nil, false).
func (c CodexConfig) AddDirsSet() ([]string, bool) {
	if c.AddDirs == nil {
		return nil, false
	}
	return append([]string{}, *c.AddDirs...), true
}

// Codex sandbox modes.
var codexSandboxes = []string{"workspace-write", "danger-full-access"}

// OpencodeConfig configures the opencode runner.
type OpencodeConfig struct {
	Bin string `toml:"bin"` // opencode executable, looked up on PATH
	// Models maps a role to its model, written provider/model.
	Models map[string]string `toml:"models"`
	// DataDir is the directory opencode keeps its data in, passed to it as its data
	// location. It must be an absolute path. "" means opencode's own default.
	DataDir string `toml:"data_dir"`
}

// KindFor returns the runner kind of a role: its entry in Roles, else Kind.
func (r RunnerConfig) KindFor(role string) string {
	if k, ok := r.Roles[role]; ok {
		return k
	}
	return r.Kind
}

// uses reports whether Kind or the runner of any role in RunnerRoles is kind.
func (r RunnerConfig) uses(kind string) bool {
	if r.Kind == kind {
		return true
	}
	for _, role := range RunnerRoles {
		if r.KindFor(role) == kind {
			return true
		}
	}
	return false
}

// fixerRole is not a runner role: fix attempts run as implementer attempts, on the
// implementer's runner and model. A [runner.roles] entry for it is rejected; a
// [runner.opencode.models] entry for it is accepted and ignored, so that opencode configs
// written when it was required still load.
const fixerRole = "fixer"

// validate reports every problem of the [runner] kinds, binaries and models through add.
func (r RunnerConfig) validate(add func(format string, a ...any)) {
	if !oneOf(r.Kind, RunnerKinds) {
		add("runner.kind must be one of %v, got %q", RunnerKinds, r.Kind)
	}
	for _, role := range sortedKeys(r.Roles) {
		if role == fixerRole {
			add(`runner.roles.fixer = %q is not supported yet; use runner.roles.implementer (fix attempts run on the implementer's runner)`, r.Roles[role])
		} else if !oneOf(role, RunnerRoles) {
			add("runner.roles.%s: unknown role, rename it to one of %v or remove it", role, RunnerRoles)
		} else if k := r.Roles[role]; !oneOf(k, RunnerKinds) {
			add("runner.roles.%s must be one of %v, got %q", role, RunnerKinds, k)
		}
	}
	for _, role := range sortedKeys(r.Opencode.Models) {
		m := r.Opencode.Models[role]
		if role == fixerRole {
			continue
		}
		if !oneOf(role, RunnerRoles) {
			add("runner.opencode.models.%s: unknown role, rename it to one of %v or remove it", role, RunnerRoles)
		} else if provider, model, _ := strings.Cut(m, "/"); provider == "" || model == "" {
			add("runner.opencode.models.%s: %q is not a model id, write it as \"provider/model\"", role, m)
		}
	}
	for _, role := range RunnerRoles {
		if _, ok := r.Opencode.Models[role]; !ok && r.KindFor(role) == "opencode" {
			add("runner.opencode.models.%s is required because the %s runs on opencode; set it to \"provider/model\"", role, role)
		}
	}
	if r.uses("fake") && r.FakeScript == "" {
		add("runner.fake_script is required when runner.kind or a runner.roles entry is \"fake\"")
	}
	if r.uses("claude") && r.ClaudeBin == "" {
		add("runner.claude_bin must not be empty")
	}
	if r.uses("opencode") && r.Opencode.Bin == "" {
		add("runner.opencode.bin must not be empty; set it to the opencode executable")
	}
	if r.Opencode.DataDir != "" && !filepath.IsAbs(r.Opencode.DataDir) {
		add("runner.opencode.data_dir must be an absolute path, got %q", r.Opencode.DataDir)
	}
	r.validateCodex(add)
}

// validateCodex reports every problem of [runner.codex].
func (r RunnerConfig) validateCodex(add func(format string, a ...any)) {
	for _, role := range sortedKeys(r.Codex.Models) {
		m := r.Codex.Models[role]
		if role == fixerRole {
			continue
		}
		if !oneOf(role, RunnerRoles) {
			add("runner.codex.models.%s: unknown role, rename it to one of %v or remove it", role, RunnerRoles)
		} else if m == "" || strings.ContainsAny(m, " \t\r\n") || strings.TrimSpace(m) == "" {
			add("runner.codex.models.%s: %q is not a model slug, set it to a non-empty model listed by `codex debug models` without whitespace", role, m)
		}
	}
	for _, role := range RunnerRoles {
		if _, ok := r.Codex.Models[role]; !ok && r.KindFor(role) == "codex" {
			add("runner.codex.models.%s is required because the %s runs on codex; set it to a model listed by `codex debug models`", role, role)
		}
	}
	if r.uses("codex") && r.Codex.Bin == "" {
		add("runner.codex.codex_bin must not be empty; set it to the codex executable")
	}
	if !oneOf(r.Codex.Sandbox, codexSandboxes) {
		add("runner.codex.sandbox must be one of %v, got %q", codexSandboxes, r.Codex.Sandbox)
	}
	if r.Codex.AddDirs != nil {
		for i, d := range *r.Codex.AddDirs {
			if !filepath.IsAbs(d) {
				add("runner.codex.add_dirs[%d] must be an absolute path, got %q", i, d)
			}
		}
	}
}

// HostConfig selects where worker processes run.
type HostConfig struct {
	Kind string `toml:"kind"` // "auto", "exec", "herdr" or "tmux"
	// TmuxBin is the tmux executable, looked up on PATH.
	TmuxBin string `toml:"tmux_bin"`
	// KeepFailed is how long a failed worker's pane stays open for inspection; 0 closes it at once.
	KeepFailed Duration `toml:"keep_failed"`
	// Workspace is the herdr workspace (label or id) where every agent and gate tab opens.
	// "" means the workspace of the process that starts mill (HERDR_WORKSPACE_ID).
	Workspace string `toml:"workspace"`
}

// Size maps a task size to a model (PL6).
type Size struct {
	Model string `toml:"model"`
}

// RolesConfig holds the models of the non-implementing roles.
type RolesConfig struct {
	// Planner is the model that plans goals.
	Planner string `toml:"planner"`
	// VerifierMin is the lowest model a verifier runs on; a verifier never runs below the
	// implementer's tier.
	VerifierMin string `toml:"verifier_min"`
}

// Budget holds the spending limits (BG1, BG2, BG6).
type Budget struct {
	// Count selects the tokens counted against limits. Always BudgetCount; not a file setting.
	Count budget.Count `toml:"-"`
	// VerifierShare is the share of a task size's attempt limits reserved before the verifier
	// runs (0 < share <= 1).
	VerifierShare float64               `toml:"verifier_share"`
	Attempt       budget.Limits         `toml:"attempt"`
	Size          map[string]SizeBudget `toml:"size"`
	Task          budget.Limits         `toml:"task"`
	Goal          budget.Limits         `toml:"goal"`
}

// SizeBudget overrides the attempt limits for one task size.
type SizeBudget struct {
	Attempt budget.Limits `toml:"attempt"`
}

// Known values.
var (
	RunnerKinds      = []string{"claude", "opencode", "codex", "fake"}
	RunnerRoles      = []string{"planner", "implementer", "verifier", "resolver"}
	HostKinds        = []string{"auto", "exec", "herdr", "tmux"}
	OwnsPolicies     = []string{"warn", "enforce", "off"}
	CleanOnLandModes = []string{"all", "local", "off"}
	PublishModes     = []string{"auto", "manual"}
	RestackGateModes = []string{"local", "ci"}
	SizeNames        = []string{"S", "M", "L"}
	Complexities     = []string{"low", "medium", "high"}
)

// ForgeWorkflowPushModes are the values of forge_workflow_push.
var ForgeWorkflowPushModes = []string{"yes", "no", "unknown"}

// Values that used to be config keys and are now fixed. See removedKeys.
const (
	// StartChildrenOn is when a dependent task may start: once its parents are verified.
	StartChildrenOn = "verified"
	// GateRerun: the gate always re-runs failed commands once.
	GateRerun = true
	// GateCheckBase: the gate always runs still-failing commands on the task's starting point.
	GateCheckBase = true
	// BudgetCount is the set of tokens counted against budget limits.
	BudgetCount = budget.CountBillable
	// APITimeout bounds one API request of a claude run.
	APITimeout = 15 * time.Minute
	// GateLoadWait bounds how long a gate waits for the load to drop below gate_max_load.
	GateLoadWait = 60 * time.Minute
	// MergeCheckInterval is the time between checks for merged tasks.
	MergeCheckInterval = time.Minute
	// WatchInterval is the time between keeper passes while `mill run` watches the goals.
	WatchInterval = time.Minute
)

// removedKey is a config key that is no longer a setting: mill always uses fixed.
type removedKey struct {
	key   string // dotted key
	fixed any    // the value mill always uses: string, bool or time.Duration
	does  string // what mill now does
	todo  string // what to do
}

const deleteIt = "delete the line from .mill/config.toml"

var removedKeys = []removedKey{
	{"start_children_on", StartChildrenOn, "a dependent task starts once its parents are verified", deleteIt},
	{"gate_rerun", GateRerun, "the gate always re-runs failed commands once and reports those that then pass as flaky", deleteIt},
	{"gate_check_base", GateCheckBase, "the gate always runs still-failing commands on the task's starting point", deleteIt},
	{"budget.count", string(BudgetCount), `budget limits always count billable tokens (input, output and cache writes)`, deleteIt},
	{"runner.api_timeout", APITimeout, "each API request of a claude run is bounded by " + fmtDur(APITimeout), deleteIt},
	{"gate_load_wait", GateLoadWait, "a gate waits up to " + fmtDur(GateLoadWait) + " for the load to drop below gate_max_load", deleteIt},
	{"merge_check_interval", MergeCheckInterval, "checks for merged tasks run " + fmtDur(MergeCheckInterval) + " apart", deleteIt},
	{"watch_interval", WatchInterval, "keeper passes run " + fmtDur(WatchInterval) + " apart", deleteIt},
}

// fmtDur writes d as config files do: "1m" rather than "1m0s".
func fmtDur(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// fixedText is the fixed value as a config file writes it.
func (k removedKey) fixedText() string {
	switch v := k.fixed.(type) {
	case time.Duration:
		return fmtDur(v)
	case string:
		return v
	}
	return fmt.Sprint(k.fixed)
}

// isFixed reports whether v, as decoded from TOML, equals the fixed value. Durations compare
// by parsed value, so "60s" equals "1m".
func (k removedKey) isFixed(v any) bool {
	switch f := k.fixed.(type) {
	case time.Duration:
		s, ok := v.(string)
		if !ok {
			return false
		}
		d, err := time.ParseDuration(s)
		return err == nil && d == f
	case bool:
		b, ok := v.(bool)
		return ok && b == f
	case string:
		s, ok := v.(string)
		return ok && s == f
	}
	return false
}

// checkRemovedKeys finds the removed keys text sets. A key set to its fixed value yields a
// warning; a key set to any other value yields an error. Every such key is reported. Text the
// probe cannot decode is left to the main decode, which reports it.
func checkRemovedKeys(text string) (warnings []string, err error) {
	var probe map[string]any
	if _, err := toml.Decode(text, &probe); err != nil {
		return nil, nil
	}
	var errs []error
	for _, k := range removedKeys {
		v, ok := lookup(probe, k.key)
		if !ok {
			continue
		}
		if k.isFixed(v) {
			warnings = append(warnings, fmt.Sprintf("config: %s is no longer a setting (mill always uses %s); %s", k.key, k.fixedText(), k.todo))
			continue
		}
		errs = append(errs, fmt.Errorf("config: %s is gone, it is no longer a setting (the file sets %s): %s; %s", k.key, tomlValue(v), k.does, k.todo))
	}
	return warnings, errors.Join(errs...)
}

// lookup returns the value at the dotted key in a decoded TOML document.
func lookup(doc map[string]any, dotted string) (any, bool) {
	parts := strings.Split(dotted, ".")
	cur := doc
	for _, p := range parts[:len(parts)-1] {
		next, ok := cur[p].(map[string]any)
		if !ok {
			return nil, false
		}
		cur = next
	}
	v, ok := cur[parts[len(parts)-1]]
	return v, ok
}

// tomlValue writes a decoded TOML value for an error message.
func tomlValue(v any) string {
	if s, ok := v.(string); ok {
		return strconv.Quote(s)
	}
	return fmt.Sprint(v)
}

// mapPlaceholders names the key of each map table in AcceptedKeys, by the dotted path of the
// map, as docs/CONFIG.md writes it.
var mapPlaceholders = map[string]string{
	"runner.roles":           "<role>",
	"runner.opencode.models": "<role>",
	"runner.codex.models":    "<role>",
	"sizes":                  "<size>",
	"models":                 "<size>",
	"models.<size>":          "<complexity>",
	"budget.size":            "<size>",
	"prices":                 "<model>",
}

// textUnmarshaler is the type of fields decoded from one TOML value by their own method,
// such as Duration.
var textUnmarshaler = reflect.TypeFor[interface{ UnmarshalText([]byte) error }]()

// AcceptedKeys returns the dotted names of every key the loader accepts, sorted, found by
// walking the toml tags of Config. A map table is written with a placeholder for its key
// (<size>, <complexity>, <role>, <model>) and an array of tables with [], as in
// docs/CONFIG.md: "models.<size>.<complexity>", "broad_checks[].pattern". Removed keys are
// not settings and are not listed.
func AcceptedKeys() []string {
	var keys []string
	var walk func(prefix string, t reflect.Type)
	walk = func(prefix string, t reflect.Type) {
		if t.Kind() == reflect.Pointer {
			t = t.Elem()
		}
		switch {
		case reflect.PointerTo(t).Implements(textUnmarshaler):
			keys = append(keys, prefix)
		case t.Kind() == reflect.Struct:
			for i := range t.NumField() {
				f := t.Field(i)
				name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
				if !f.IsExported() || name == "-" || name == "" {
					continue
				}
				if prefix != "" {
					name = prefix + "." + name
				}
				walk(name, f.Type)
			}
		case t.Kind() == reflect.Map:
			ph, ok := mapPlaceholders[prefix]
			if !ok {
				ph = "<key>"
			}
			walk(prefix+"."+ph, t.Elem())
		case t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Struct:
			walk(prefix+"[]", t.Elem())
		default:
			keys = append(keys, prefix)
		}
	}
	walk("", reflect.TypeFor[Config]())
	sort.Strings(keys)
	return keys
}

// isRemovedKey reports whether dotted is one of removedKeys.
func isRemovedKey(dotted string) bool {
	for _, k := range removedKeys {
		if k.key == dotted {
			return true
		}
	}
	return false
}

// Default returns the built-in defaults. DefaultTOML documents the same values.
func Default() Config {
	return Config{
		CheckCmd:             "",
		BaseBranch:           "main",
		Remote:               "origin",
		MaxParallel:          2,
		MaxParallelGates:     1,
		MaxInFlight:          3,
		MaxAttempts:          3,
		GCRetentionDays:      14,
		OwnsPolicy:           "warn",
		CleanOnLand:          "all",
		Publish:              "auto",
		PublishStacked:       false,
		ForgeWorkflowPush:    "unknown",
		WorktreeRoot:         "",
		GateTimeout:          Duration{20 * time.Minute},
		GateLoadWait:         Duration{GateLoadWait},
		GateRerun:            GateRerun,
		GateCheckBase:        GateCheckBase,
		GateNice:             DefaultGateNice(),
		ImplementerRunsCheck: false,
		EnvAllow:             []string{},
		HookTimeout:          Duration{60 * time.Second},
		StatusInterval:       Duration{2 * time.Minute},
		CIProbeTimeout:       Duration{30 * time.Minute},
		CIStartGrace:         Duration{10 * time.Minute},
		WatchAfterRun:        true,
		WatchInterval:        Duration{WatchInterval},
		AutoWatch:            true,
		AutoApproveFlakyFix:  true,
		BatteryMode:          true,
		BatteryMinLevel:      20,
		MergeCheckInterval:   Duration{MergeCheckInterval},
		NeedsBranches:        []string{"progress/*"},
		RestackGate:          "local",
		Runner: RunnerConfig{
			Kind:           "claude",
			ClaudeBin:      "claude",
			AttemptTimeout: Duration{30 * time.Minute},
			APITimeout:     Duration{APITimeout},
			Opencode:       OpencodeConfig{Bin: "opencode"},
			Codex:          CodexConfig{Bin: "codex", Sandbox: "workspace-write"},
		},
		Host: HostConfig{Kind: "auto", TmuxBin: "tmux", KeepFailed: Duration{0}},
		Models: map[string]map[string]string{
			"S": {"low": "haiku", "medium": "sonnet", "high": "opus"},
			"M": {"low": "sonnet", "medium": "opus", "high": "opus"},
		},
		ModelTiers: []string{"haiku", "sonnet", "opus"},
		Roles:      RolesConfig{Planner: "opus", VerifierMin: "sonnet"},
		Budget: Budget{
			Count:         BudgetCount,
			VerifierShare: 0.25,
			Attempt:       budget.Limits{USD: 2, Tokens: 400_000},
			Size: map[string]SizeBudget{
				"S": {Attempt: budget.Limits{USD: 1, Tokens: 200_000}},
				"M": {Attempt: budget.Limits{USD: 3, Tokens: 600_000}},
			},
			Task: budget.Limits{USD: 8},
			Goal: budget.Limits{Tokens: 6_000_000},
		},
	}
}

// MaxLoadEnv is the environment variable that overrides gate_max_load. Empty means unset.
const MaxLoadEnv = "MILL_GATE_MAX_LOAD"

// maxLoadOverride reads MaxLoadEnv; set reports whether it holds a value.
func maxLoadOverride() (v float64, set bool, err error) {
	s := os.Getenv(MaxLoadEnv)
	if s == "" {
		return 0, false, nil
	}
	v, err = strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || math.IsNaN(v) {
		return 0, true, fmt.Errorf("environment variable %s must be a number >= 0 (0 disables the load check), got %q: fix or unset it", MaxLoadEnv, s)
	}
	return v, true, nil
}

// MaxLoad is the effective gate_max_load on a machine with cpus CPUs: MaxLoadEnv when it
// holds a valid number, else the configured value, else 2 x cpus. 0 means the load check is
// disabled. Validate rejects an invalid MaxLoadEnv.
func (c Config) MaxLoad(cpus int) float64 {
	if v, set, err := maxLoadOverride(); set && err == nil {
		return v
	}
	if c.GateMaxLoad == nil {
		return float64(2 * cpus)
	}
	return *c.GateMaxLoad
}

// DefaultGateNice is the default gate_nice: 10 on darwin and linux, where nice is standard,
// 0 elsewhere.
func DefaultGateNice() int {
	switch runtime.GOOS {
	case "darwin", "linux":
		return 10
	}
	return 0
}

// DefaultTOML is the config file `mill init` writes. Decoding it yields Default().
const DefaultTOML = `# mill project configuration. Commit this file; .mill/runs/ and the database are ignored.

# The gate: run with "sh -c" in each task's worktree. Required: an empty gate fails every task.
check_cmd = ""

base_branch = "main"
remote = "origin"
max_parallel = 2          # tasks running an agent at the same time
max_parallel_gates = 1    # gates running at the same time, across all mill processes
# max_in_flight = 3       # tasks started and not finished (agents and gates); default max_parallel + max_parallel_gates
max_attempts = 3          # implement attempts per run before it is blocked
# gc_retention_days = 14  # days ` + "`mill gc`" + ` keeps run logs of landed or dropped tasks and stored gate results
owns_policy = "warn"      # changes outside a task's owns: "warn" (verifier must justify them), "enforce" (finding, no gate) or "off"

clean_on_land = "all"     # when sync finds a task landed, remove: "all" (worktree, local branch, remote review branch), "local" (worktree and local branch) or "off"
# publish = "auto"  # auto: verified tasks are published as draft PRs at once; manual: they wait for ` + "`mill review approve`" + `
# commit_message = ""    # Go text/template of the published commit message; "" = the default: the task title, a blank line, then the pr_description default.
#                         # mill always appends the Mill-Task, Mill-Goal, Mill-Repo and Mill-Base trailers; the first line must not render empty
# pr_description = ""    # Go text/template of the description the on_publish and on_update hooks get; "" = the default commit message without its subject line
#   fields of both: .Title .TaskID .GoalID .GoalTitle .Stacked (e.g. "on main @0123abcd") .Acceptance (list) .GatePassed (bool) .GateSHA
#   .GateCommands (list) .Verdict .Summary .SummaryCut (bool: the summary was cut) .CostUSD (number) .Attempts (number), e.g.
#   commit_message = "{{.Title}}\n\nTask: {{.TaskID}}\n{{range .Acceptance}}- {{.}}\n{{end}}"

worktree_root = ""        # where task worktrees live; "" = ~/.cache/mill/worktrees
gate_timeout = "20m"      # per gate command
# gate_nice = 10          # run gate commands under "nice -n <value>"; 0 disables. Default: 10 on macOS and Linux, 0 elsewhere
# merge_check_cmd = ""    # run after a task is verified, on it merged with its verified siblings in the same directories, e.g. "go vet ./..."; empty = off
# merge_check_task_checks = false  # also run the task checks of the merged tasks in the merge check
implementer_runs_check = false   # true: implementer, fixer and resolver agents run check_cmd themselves; false: only the gate runs it
env_allow = []            # extra env vars for workers and gates, e.g. ["GOPROXY", "NPM_TOKEN"]
# test_reports = []       # report files mill reads after each gate command, relative globs, ** allowed, e.g. ["**/build/test-results/**/TEST-*.xml"]
# build_outputs = []      # paths the owns check, gate reuse and the unchanged-worktree check ignore, e.g. ["out/"]
# narrow_check = ""       # command agents run to check only what they changed, e.g. "go test ./internal/..."
# verify_hint = ""        # how the verifier should verify changes, e.g. "run the tests of the changed packages"
# broad_checks = []       # commands that check the whole project, e.g. [{ pattern = "^make check", except = "-run" }]
# covering_checks = []    # commands that cover the task's checks, e.g. [{ pattern = "^go test \\./\\.\\.\\." }]
# rerun = { match = '^go test (?P<args>.*)', except = "-run", cmd = "go test -run '{tests}' {args}" }   # re-run only failed tests; match needs an args group
#   optional: test = "--tests '{test}'" (per-test template, {test} required) and module = ":{module}:test" (per-module template, {module} required), so a narrowed rerun also works for commands match does not cover, e.g. make check
#   optional: stress = "make stress TESTS={tests} PKGS='{args}'" (runs the named tests while the machine is overloaded, {tests} required; gate re-runs do not use it)
# skip_patterns = []      # find skipped tests in changed files, e.g.
#   [{ files = ["*_test.go"], pattern = '\bt\.Skip(f|Now)?\(', comments = ["//"], declarations = ['^func (?P<method>Test\w*)\('], not_methods = ["TestMain"], next_declaration = false }]
# gate_env = []           # NAME=VALUE entries set for gate commands, e.g. ["CGO_ENABLED=0"]
# agent_env = []          # NAME=VALUE entries set for implementer, verifier and fixer processes, e.g. ["GOFLAGS=-p=2"]
# gate_max_load = 4       # hold back a new gate command while the load average is above this; 0 disables. Default: 2 x CPU count. MILL_GATE_MAX_LOAD overrides it
# battery_mode = true     # read live: on battery power, run one agent and one gate at a time
# battery_min_level = 20  # read live: on battery below this charge percent no new agent or gate starts; 0-100, 0 turns the floor off
# spare_processes = []    # regexps of command lines of processes gate commands may leave running, e.g. a build daemon
# doctor_cmds = []        # commands that check the toolchain, e.g. ["go version"]
# ignored_paths = []      # worktree paths mill ignores, e.g. ["out/"]
# on_publish = ""         # shell command run with "sh -c" when a task's branch is published; empty = no hook
# on_update = ""          # shell command run with "sh -c" when a task's review is updated; empty = no hook
# on_event = ""           # shell command run with "sh -c" when a task is blocked, failed, verified or landed, or something needs you; empty = no hook
# hook_env = []           # extra env vars for hook commands, e.g. ["SLACK_WEBHOOK"]
# hook_timeout = "60s"    # per hook command
# status = ""             # shell command run with "sh -c" that prints a published task's mill/status@1 JSON; empty = no status hook
# status_interval = "2m"  # how often the status hook runs
# ci_probe_timeout = "30m" # how long "mill review approve --ci-probe" waits for CI on the probe branch
# ci_start_grace = "10m"  # how long after a push mill waits for the forge to report any CI status before it reports "no CI run since the push"
# ci_reach_cmd = ""       # shell command run with "sh -c" that prints the packages a change reaches, one per line; empty = unknown
# ci_fix = false          # act on failing checks the status hook reports
# watch_after_run = true  # after its work, keep "mill run" running as a keeper until every published goal has landed
# auto_watch = true       # "mill tui" starts "mill run" for a repository with published goals and no run holding the run lock
# restart_at_login = false  # macOS: "mill run" installs a launchd agent that restarts it with its unfinished goals at login
# auto_approve_flaky_fix = true  # approve a flaky-fix draft mill created when it is unedited, all size S and within the S budget
# needs_branches = ["progress/*"]  # open PRs from matching branches are listed in Needs you as notes PRs; [] lists none
# restack_gate = "local"  # what gates a restacked task: "local" (mill runs the gate) or "ci" (the review's checks via the status hook; without a status hook, falls back to "local")

# Model families from cheapest to strongest. A model belongs to the first tier whose name it
# contains ("claude-opus-5-5" is opus); retries and verifiers move up this list.
model_tiers = ["haiku", "sonnet", "opus"]

[runner]
kind = "claude"           # or "opencode" (set runner.opencode.models), or "codex" (set runner.codex.models), or "fake" (scripted, zero tokens; set fake_script)
claude_bin = "claude"
attempt_timeout = "30m"   # per agent run

# Runner per role (planner, implementer, verifier, resolver); a role not listed uses kind.
# Fix attempts run on the implementer's runner.
# [runner.roles]
# planner = "opencode"

# [runner.opencode]
# bin = "opencode"        # opencode executable, looked up on PATH
# [runner.opencode.models]  # required for every role that runs on opencode, as provider/model
# planner = "opencode/glm-5.3"

# [runner.codex]
# codex_bin = "codex"       # codex executable, looked up on PATH
# sandbox = "workspace-write"  # or "danger-full-access"
# add_dirs = ["/abs/path"]  # extra writable directories; unset uses the machine default, [] adds none
# [runner.codex.models]     # required for every role that runs on codex, a model listed by "codex debug models"
# planner = "gpt-5.5"

[host]
kind = "auto"             # "auto": herdr inside a herdr pane (HERDR_ENV=1, herdr on PATH), else tmux inside tmux with tmux on PATH, else exec; "exec": plain processes; "herdr": always herdr, fails outside a herdr pane; "tmux": always tmux, fails outside tmux
# tmux_bin = "tmux"       # tmux executable, looked up on PATH
# keep_failed = "0s"      # how long a failed worker's pane stays open for inspection; "0s" closes it at once
# workspace = "mill"     # herdr only: open every agent and gate tab in this workspace (label or id), whoever starts mill; unset uses HERDR_WORKSPACE_ID

# Model per task size and complexity. A file with [models] uses only its entries; a file
# without [models] but with legacy [sizes.X] model = "..." blocks maps every complexity of a
# size to that model.
[models]
S = { low = "haiku", medium = "sonnet", high = "opus" }
M = { low = "sonnet", medium = "opus", high = "opus" }
# L = { low = "opus", medium = "opus", high = "opus" }

[roles]
planner = "opus"          # model that plans goals
verifier_min = "sonnet"   # verifiers run on the implementer's model or this, whichever tier is higher

[budget]
verifier_share = 0.25   # share of a task size's attempt limits reserved before the verifier runs (0 < share <= 1)

[budget.attempt]          # per attempt; 0 or absent = no limit in that unit
usd = 2.0
tokens = 400_000

[budget.size.S]
attempt = { usd = 1.0, tokens = 200_000 }
[budget.size.M]
attempt = { usd = 3.0, tokens = 600_000 }

[budget.task]
usd = 8.0

[budget.goal]
tokens = 6_000_000

# Optional price overrides, USD per million tokens, used to estimate the cost of runs that end
# without a result from claude. Keyed by model alias or id; built-in rates cover the Claude 5
# models. Quote a key that is a full model id with a slash: [prices."opencode/glm-5.3"].
# [prices.opus]
# input = 4.0
# output = 20.0
# cache_write_5m = 5.0
# cache_write_1h = 8.0
# cache_read = 0.20
`

// Load reads path on top of the defaults and validates the result. Unknown keys are errors,
// so a typo never silently falls back to a default.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, err
	}
	return Parse(string(data))
}

// Parse decodes TOML text on top of the defaults and validates the result.
func Parse(text string) (Config, error) {
	cfg := Default()
	// Maps are replaced, not merged, when the file sets them.
	cfg.Sizes = nil
	cfg.Models = nil
	cfg.ModelTiers = nil
	cfg.Budget.Size = nil
	if err := checkKeepFailed(text); err != nil {
		return Config{}, err
	}
	if err := checkCIProbeTimeout(text); err != nil {
		return Config{}, err
	}
	warnings, err := checkRemovedKeys(text)
	if err != nil {
		return Config{}, err
	}
	md, err := toml.Decode(text, &cfg)
	if err != nil {
		return Config{}, fmt.Errorf("parse config: %w", err)
	}
	var keys []string
	for _, k := range md.Undecoded() {
		// A removed key set to its fixed value is reported as a warning above.
		if !isRemovedKey(k.String()) {
			keys = append(keys, k.String())
		}
	}
	if len(keys) > 0 {
		sort.Strings(keys)
		return Config{}, fmt.Errorf("%w: %s", ErrUnknownKeys, strings.Join(keys, ", "))
	}
	def := Default()
	if !md.IsDefined("sizes") {
		cfg.Sizes = def.Sizes
	}
	// [models] wins; without it, [sizes] is the legacy mapping (Models stays nil); with
	// neither, the default mapping applies.
	if !md.IsDefined("models") && !md.IsDefined("sizes") {
		cfg.Models = def.Models
	}
	if !md.IsDefined("model_tiers") {
		cfg.ModelTiers = def.ModelTiers
	}
	if !md.IsDefined("budget", "size") {
		cfg.Budget.Size = def.Budget.Size
	}
	if !md.IsDefined("max_in_flight") {
		cfg.MaxInFlight = cfg.MaxParallel + cfg.MaxParallelGates
	}
	// An explicit needs_branches = [] stays empty; only an absent key gets the default.
	if !md.IsDefined("needs_branches") {
		cfg.NeedsBranches = def.NeedsBranches
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	if err := cfg.compileToolchain(); err != nil {
		return Config{}, err
	}
	cfg.warnings = warnings
	return cfg, nil
}

// compileToolchain compiles the regexps of the toolchain keys once and stores them, so callers
// never recompile. Validate has already reported regexps that do not compile.
func (c *Config) compileToolchain() error {
	var errs []error
	re := func(key, src string) *regexp.Regexp {
		r, err := regexp.Compile(src)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %q is not a valid regexp: %w", key, src, err))
		}
		return r
	}
	for _, rules := range []struct {
		key   string
		rules []CheckRule
	}{{"broad_checks", c.BroadChecks}, {"covering_checks", c.CoveringChecks}} {
		for i := range rules.rules {
			r := &rules.rules[i]
			r.pattern = re(fmt.Sprintf("%s[%d].pattern", rules.key, i), r.Pattern)
			if r.Except != "" {
				r.except = re(fmt.Sprintf("%s[%d].except", rules.key, i), r.Except)
			}
		}
	}
	if r := c.Rerun; r != nil {
		rr := *r
		rr.match = re("rerun.match", r.Match)
		if r.Except != "" {
			rr.except = re("rerun.except", r.Except)
		}
		c.Rerun = &rr
	}
	for i := range c.SkipPatterns {
		s := &c.SkipPatterns[i]
		s.pattern = re(fmt.Sprintf("skip_patterns[%d].pattern", i), s.Pattern)
		s.declarations = make([]*regexp.Regexp, len(s.Declarations))
		for j, d := range s.Declarations {
			s.declarations[j] = re(fmt.Sprintf("skip_patterns[%d].declarations[%d]", i, j), d)
		}
	}
	c.spareProcesses = nil
	if len(c.SpareProcesses) > 0 {
		c.spareProcesses = make([]*regexp.Regexp, len(c.SpareProcesses))
	}
	for i, p := range c.SpareProcesses {
		c.spareProcesses[i] = re(fmt.Sprintf("spare_processes[%d]", i), p)
	}
	return errors.Join(errs...)
}

// validateToolchain reports every problem of the toolchain keys through add.
func (c Config) validateToolchain(add func(format string, a ...any)) {
	compile := func(key, src string) *regexp.Regexp {
		r, err := regexp.Compile(src)
		if err != nil {
			add("%s: %q is not a valid regexp (%v); fix it using Go RE2 syntax", key, src, err)
		}
		return r
	}
	for _, rules := range []struct {
		key   string
		rules []CheckRule
	}{{"broad_checks", c.BroadChecks}, {"covering_checks", c.CoveringChecks}} {
		for i, r := range rules.rules {
			if r.Pattern == "" {
				add("%s[%d].pattern must not be empty; set a regexp of the commands to match or remove the entry", rules.key, i)
			} else {
				compile(fmt.Sprintf("%s[%d].pattern", rules.key, i), r.Pattern)
			}
			if r.Except != "" {
				compile(fmt.Sprintf("%s[%d].except", rules.key, i), r.Except)
			}
		}
	}
	if r := c.Rerun; r != nil {
		if m := compile("rerun.match", r.Match); m != nil && !slices.Contains(m.SubexpNames(), "args") {
			add("rerun.match: %q has no named group \"args\"; add one, e.g. '^go test (?P<args>.*)'", r.Match)
		}
		if r.Except != "" {
			compile("rerun.except", r.Except)
		}
		if strings.TrimSpace(r.Cmd) == "" {
			add("rerun.cmd must not be empty when rerun is set; set a command using {tests} and {args}, or remove rerun")
		}
		if r.Test != "" && !strings.Contains(r.Test, "{test}") {
			add("rerun.test: %q has no {test} placeholder; add it, e.g. \"--tests '{test}'\", or remove rerun.test", r.Test)
		}
		if r.Module != "" && !strings.Contains(r.Module, "{module}") {
			add("rerun.module: %q has no {module} placeholder; add it, e.g. \":{module}:test\", or remove rerun.module", r.Module)
		}
		if r.Stress != "" && !strings.Contains(r.Stress, "{tests}") {
			add("rerun.stress: %q has no {tests} placeholder; add it, e.g. \"make stress TESTS={tests} PKGS='{args}'\", or remove rerun.stress", r.Stress)
		}
	}
	for i, s := range c.SkipPatterns {
		if s.Pattern == "" {
			add("skip_patterns[%d].pattern must not be empty; set a regexp that marks a skip or remove the entry", i)
		} else {
			compile(fmt.Sprintf("skip_patterns[%d].pattern", i), s.Pattern)
		}
		if len(s.Files) == 0 {
			add("skip_patterns[%d].files must not be empty; list the pathspecs to scan, e.g. [\"*_test.go\"], or remove the entry", i)
		}
		for _, f := range s.Files {
			if strings.TrimSpace(f) == "" {
				add("skip_patterns[%d].files: empty entry; remove it or write a pathspec such as \"*_test.go\"", i)
			}
		}
		for _, p := range s.Comments {
			if strings.TrimSpace(p) == "" {
				add("skip_patterns[%d].comments: empty prefix would make every line a comment; remove it or write a prefix such as \"//\"", i)
			}
		}
		for j, d := range s.Declarations {
			key := fmt.Sprintf("skip_patterns[%d].declarations[%d]", i, j)
			if m := compile(key, d); m != nil && !slices.Contains(m.SubexpNames(), "class") && !slices.Contains(m.SubexpNames(), "method") {
				add("%s: %q has no named group \"class\" or \"method\"; add one, e.g. '^func (?P<method>Test\\w*)\\('", key, d)
			}
		}
	}
	for i, p := range c.SpareProcesses {
		if p == "" {
			add("spare_processes[%d] must not be empty; set a regexp of the command lines to leave running or remove the entry", i)
		} else {
			compile(fmt.Sprintf("spare_processes[%d]", i), p)
		}
	}
	checkEnvEntries(add, "gate_env", c.GateEnv)
	checkEnvEntries(add, "agent_env", c.AgentEnv)
}

// checkEnvEntries reports each entry of the NAME=VALUE list key that is not a valid pair.
func checkEnvEntries(add func(format string, a ...any), key string, entries []string) {
	for _, e := range entries {
		name, _, ok := strings.Cut(e, "=")
		if !ok {
			add("%s: %q is not NAME=VALUE; write it as e.g. \"%s=value\"", key, e, e)
		} else if !envKeyRe.MatchString(name) {
			add("%s: %q has an invalid variable name %q; use letters, digits and underscores, not starting with a digit", key, e, name)
		}
	}
}

// checkKeepFailed reports a host.keep_failed that is not a duration string. The TOML decoder's
// own error for a bad duration does not name the key, so the value is read here first. Text the
// probe cannot decode is left to the main decode, which reports it.
func checkKeepFailed(text string) error {
	var probe struct {
		Host struct {
			KeepFailed *string `toml:"keep_failed"`
		} `toml:"host"`
	}
	if _, err := toml.Decode(text, &probe); err != nil || probe.Host.KeepFailed == nil {
		return nil
	}
	if _, err := time.ParseDuration(*probe.Host.KeepFailed); err != nil {
		return fmt.Errorf("host.keep_failed: %q is not a duration such as \"0s\" or \"5m\": %w", *probe.Host.KeepFailed, err)
	}
	return nil
}

// checkCIProbeTimeout reports a ci_probe_timeout that is not a duration string, naming the
// key, as checkKeepFailed does for host.keep_failed.
func checkCIProbeTimeout(text string) error {
	var probe struct {
		CIProbeTimeout *string `toml:"ci_probe_timeout"`
	}
	if _, err := toml.Decode(text, &probe); err != nil || probe.CIProbeTimeout == nil {
		return nil
	}
	if _, err := time.ParseDuration(*probe.CIProbeTimeout); err != nil {
		return fmt.Errorf("ci_probe_timeout: %q is not a duration such as \"30m\" or \"1h\": %w", *probe.CIProbeTimeout, err)
	}
	return nil
}

// checkRelPaths reports every entry of the list key that is empty, absolute or has a ".."
// segment: entries are paths relative to the worktree.
func checkRelPaths(add func(format string, a ...any), key string, entries []string) {
	for _, e := range entries {
		switch {
		case strings.TrimSpace(e) == "":
			add("%s: empty entry; remove it or write a path relative to the worktree", key)
		case strings.HasPrefix(e, "/") || filepath.IsAbs(e):
			add("%s: %q is absolute; write it relative to the worktree, e.g. %q", key, e, strings.TrimLeft(filepath.ToSlash(e), "/"))
		case slices.Contains(strings.Split(filepath.ToSlash(e), "/"), ".."):
			add("%s: %q has a \"..\" segment; write a path inside the worktree without \"..\"", key, e)
		}
	}
}

// Validate checks every field and reports all problems at once.
func (c Config) Validate() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.BaseBranch == "" {
		add("base_branch must not be empty")
	}
	if c.Remote == "" {
		add("remote must not be empty")
	}
	if c.MaxParallel < 1 {
		add("max_parallel must be >= 1, got %d", c.MaxParallel)
	}
	if c.MaxParallelGates < 1 {
		add("max_parallel_gates must be >= 1, got %d", c.MaxParallelGates)
	}
	if c.MaxInFlight < c.MaxParallel {
		add("max_in_flight must be >= max_parallel (%d), got %d; raise it or remove it to use max_parallel + max_parallel_gates", c.MaxParallel, c.MaxInFlight)
	}
	if c.MaxAttempts < 1 {
		add("max_attempts must be >= 1, got %d", c.MaxAttempts)
	}
	if c.GCRetentionDays < 1 {
		add("gc_retention_days must be >= 1, got %d", c.GCRetentionDays)
	}
	if !oneOf(c.CleanOnLand, CleanOnLandModes) {
		add("clean_on_land must be one of %v, got %q", CleanOnLandModes, c.CleanOnLand)
	}
	if !oneOf(c.Publish, PublishModes) {
		add("publish must be auto|manual, got %q", c.Publish)
	}
	if !oneOf(c.ForgeWorkflowPush, ForgeWorkflowPushModes) {
		add("forge_workflow_push must be one of %v, got %q: set it to \"yes\" or \"no\", or remove it for \"unknown\"", ForgeWorkflowPushModes, c.ForgeWorkflowPush)
	}
	c.validateMessages(add)
	if !oneOf(c.RestackGate, RestackGateModes) {
		add("restack_gate must be one of %v, got %q", RestackGateModes, c.RestackGate)
	}
	if !oneOf(c.OwnsPolicy, OwnsPolicies) {
		add("owns_policy must be one of %v, got %q", OwnsPolicies, c.OwnsPolicy)
	}
	c.Runner.validate(add)
	if c.Runner.AttemptTimeout.Duration <= 0 {
		add("runner.attempt_timeout must be > 0")
	}
	if c.GateTimeout.Duration <= 0 {
		add("gate_timeout must be > 0")
	}
	if c.GateNice < 0 {
		add("gate_nice must be >= 0 (0 disables nice), got %d", c.GateNice)
	}
	if c.BatteryMinLevel < 0 || c.BatteryMinLevel > 100 {
		add("battery_min_level must be between 0 and 100 (0 turns the floor off), got %d", c.BatteryMinLevel)
	}
	if c.GateMaxLoad != nil && (*c.GateMaxLoad < 0 || math.IsNaN(*c.GateMaxLoad)) {
		add("gate_max_load must be >= 0 (0 disables the load check), got %v", *c.GateMaxLoad)
	}
	if _, _, err := maxLoadOverride(); err != nil {
		add("%w", err)
	}
	for _, k := range c.EnvAllow {
		if !envKeyRe.MatchString(k) {
			add("env_allow: %q is not a valid environment variable name", k)
		}
	}
	checkRelPaths(add, "test_reports", c.TestReports)
	checkRelPaths(add, "build_outputs", c.BuildOutputs)
	c.validateToolchain(add)
	if c.HookTimeout.Duration <= 0 {
		add("hook_timeout must be > 0, got %s", c.HookTimeout)
	}
	for _, p := range c.NeedsBranches {
		if _, err := path.Match(p, ""); err != nil {
			add("needs_branches entry %q is not a valid glob: %v; fix it in .mill/config.toml", p, err)
		}
	}
	if c.StatusInterval.Duration <= 0 {
		add("status_interval must be > 0, got %s", c.StatusInterval)
	}
	if c.CIProbeTimeout.Duration <= 0 {
		add("ci_probe_timeout must be > 0, got %s", c.CIProbeTimeout)
	}
	if c.CIStartGrace.Duration <= 0 {
		add("ci_start_grace must be > 0, got %s; set it to a duration such as \"10m\"", c.CIStartGrace)
	}
	for _, k := range c.HookEnv {
		if !envKeyRe.MatchString(k) {
			add("hook_env: %q is not a valid environment variable name", k)
		}
	}
	if !oneOf(c.Host.Kind, HostKinds) {
		add("host.kind must be one of %v, got %q", HostKinds, c.Host.Kind)
	}
	if c.Host.KeepFailed.Duration < 0 {
		add("host.keep_failed must be >= 0, got %s", c.Host.KeepFailed)
	}
	if c.Host.Workspace != "" && strings.TrimSpace(c.Host.Workspace) == "" {
		add("host.workspace is blank; set it to a herdr workspace label or id, or remove the key")
	}
	for name, s := range c.Sizes {
		if !oneOf(name, SizeNames) {
			add("sizes.%s: unknown size, want one of %v", name, SizeNames)
		}
		if s.Model == "" {
			add("sizes.%s.model must not be empty", name)
		}
	}
	for size, byComplexity := range c.Models {
		if !oneOf(size, SizeNames) {
			add("models.%s: unknown size, want one of %v", size, SizeNames)
		}
		for cx, m := range byComplexity {
			if !oneOf(cx, Complexities) {
				add("models.%s.%s: unknown complexity, want one of %v", size, cx, Complexities)
			}
			if m == "" {
				add("models.%s.%s must not be empty", size, cx)
			}
		}
	}
	if len(c.ModelTiers) == 0 {
		add("model_tiers must not be empty")
	}
	seen := map[string]bool{}
	for _, t := range c.ModelTiers {
		if t == "" {
			add("model_tiers: tier names must not be empty")
		} else if seen[t] {
			add("model_tiers: %q appears more than once", t)
		}
		seen[t] = true
	}
	if c.Roles.Planner == "" {
		add("roles.planner must not be empty")
	}
	if c.Roles.VerifierMin == "" {
		add("roles.verifier_min must not be empty")
	}
	for name, r := range c.Prices {
		for key, v := range map[string]float64{"input": r.Input, "output": r.Output,
			"cache_write_5m": r.CacheWrite5m, "cache_write_1h": r.CacheWrite1h, "cache_read": r.CacheRead} {
			if v < 0 {
				add("prices.%s.%s must be >= 0, got %v", name, key, v)
			}
		}
	}
	if s := c.Budget.VerifierShare; !(s > 0 && s <= 1) {
		add("budget.verifier_share must be > 0 and <= 1, got %v", s)
	}
	check := func(name string, l budget.Limits) {
		if l.USD < 0 || math.IsNaN(l.USD) {
			add("budget.%s.usd must be >= 0 (0 means no limit), got %v", name, l.USD)
		}
		if l.Tokens < 0 {
			add("budget.%s.tokens must be >= 0 (0 means no limit), got %d", name, l.Tokens)
		}
	}
	check("attempt", c.Budget.Attempt)
	check("task", c.Budget.Task)
	check("goal", c.Budget.Goal)
	for name, sb := range c.Budget.Size {
		if !oneOf(name, SizeNames) {
			add("budget.size.%s: unknown size, want one of %v", name, SizeNames)
		}
		check("size."+name+".attempt", sb.Attempt)
	}
	return errors.Join(errs...)
}

// AutoPublish reports whether verified tasks are published as draft PRs at once: true only
// when publish is "auto".
func (c Config) AutoPublish() bool {
	return c.Publish == "auto"
}

// RestackGateCI reports whether restacked tasks are gated by the review's checks: true only
// when restack_gate is "ci" and a status hook is configured to read them.
func (c Config) RestackGateCI() bool {
	return c.RestackGate == "ci" && strings.TrimSpace(c.Status) != ""
}

// AttemptBudget returns the per-attempt limits for a task of the given size: the default
// attempt limits with that size's non-zero values on top.
func (c Config) AttemptBudget(size string) budget.Limits {
	return c.Budget.Attempt.Override(c.Budget.Size[size].Attempt)
}

// VerifierBudget returns the limits reserved for the verifier of a task of the given size: each
// non-zero unit of AttemptBudget(size) times Budget.VerifierShare. Tokens round up; a zero
// (unlimited) unit stays zero.
func (c Config) VerifierBudget(size string) budget.Limits {
	l := c.AttemptBudget(size)
	if l.USD != 0 {
		l.USD *= c.Budget.VerifierShare
	}
	if l.Tokens != 0 {
		l.Tokens = int64(math.Ceil(float64(l.Tokens) * c.Budget.VerifierShare))
	}
	return l
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Worktrees returns the directory holding task worktrees for the repository at root:
// <worktree_root>/<repo name>-<short hash of root>. home is the user's home directory.
func (c Config) Worktrees(root, home string) string {
	base := c.WorktreeRoot
	if base == "" {
		base = filepath.Join(home, ".cache", "mill", "worktrees")
	} else if strings.HasPrefix(base, "~/") {
		base = filepath.Join(home, base[2:])
	}
	return filepath.Join(base, repoKey(root))
}

// Model returns the model for a task size at medium complexity, or "" if there is no mapping.
func (c Config) Model(size string) string {
	m, _ := c.TaskModel(size, "medium", "")
	return m
}

// TaskModel picks the model for a task: the override when one is given, else the mapping for
// size and complexity. why says where the model came from; when there is no mapping, model
// is "" and why names the config key to add.
func (c Config) TaskModel(size, complexity, override string) (model, why string) {
	if override != "" {
		return override, "override"
	}
	if c.Models == nil {
		if m := c.Sizes[size].Model; m != "" {
			return m, fmt.Sprintf("mapping %s/%s (sizes fallback)", size, complexity)
		}
		return "", fmt.Sprintf("no model for size %q: add [sizes.%s] model = \"...\" or a [models] section with %s.%s", size, size, size, complexity)
	}
	if m := c.Models[size][complexity]; m != "" {
		return m, fmt.Sprintf("mapping %s/%s", size, complexity)
	}
	return "", fmt.Sprintf("no model for size %q, complexity %q: add %s = \"...\" to [models.%s]", size, complexity, complexity, size)
}

// Tier returns the index in ModelTiers of the first tier name contained in model, or -1 when
// the model belongs to no tier.
func (c Config) Tier(model string) int {
	for i, t := range c.ModelTiers {
		if t != "" && strings.Contains(model, t) {
			return i
		}
	}
	return -1
}

// Escalate returns the model steps tiers above model, capped at the top tier. A model that
// belongs to no tier, or that would not move, is returned unchanged.
func (c Config) Escalate(model string, steps int) string {
	t := c.Tier(model)
	if t < 0 || steps <= 0 {
		return model
	}
	n := min(t+steps, len(c.ModelTiers)-1)
	if n == t {
		return model
	}
	return c.ModelTiers[n]
}

// VerifierModel returns the model a verifier runs on for an implementer on impl: the higher of
// impl and Roles.VerifierMin by tier. An untiered impl is returned unchanged.
func (c Config) VerifierModel(impl string) string {
	it := c.Tier(impl)
	if it < 0 {
		return impl
	}
	if c.Tier(c.Roles.VerifierMin) > it {
		return c.Roles.VerifierMin
	}
	return impl
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func oneOf(v string, set []string) bool {
	for _, s := range set {
		if v == s {
			return true
		}
	}
	return false
}

// repoKey names a repository's worktree directory: its base name plus a short FNV hash of
// the full path, so two repositories with the same name never share a directory.
func repoKey(root string) string {
	var h uint32 = 2166136261
	for i := 0; i < len(root); i++ {
		h ^= uint32(root[i])
		h *= 16777619
	}
	return fmt.Sprintf("%s-%08x", filepath.Base(root), h)
}

// RenderDefaultTOML returns DefaultTOML with base_branch set to branch, keeping its comments.
func RenderDefaultTOML(branch string) string {
	return strings.Replace(DefaultTOML, `base_branch = "main"`, "base_branch = "+strconv.Quote(branch), 1)
}
