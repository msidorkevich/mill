// Package planner turns a goal into a plan with a planner agent (PL1, PL4): it surveys the
// repository, prompts the agent for a plan matching PlanSchema, and validates the result.
package planner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/runner"
)

// Survey limits.
const (
	maxSurveyFiles  = 400
	maxReadmeLines  = 80
	surveyNoChecker = "(none configured)"
)

// buildFiles are the common build files Survey looks for at the repository root.
var buildFiles = []string{
	"go.mod", "package.json", "Cargo.toml", "pyproject.toml", "setup.py", "requirements.txt",
	"Makefile", "CMakeLists.txt", "build.gradle", "pom.xml", "Gemfile", "composer.json",
	"mix.exs", "deno.json", "justfile",
}

// Tools are the read-only tools the planner may use.
var Tools = []string{"Read", "Glob", "Grep"}

// Survey returns a short text survey of the repository at root for the planner (P2): the
// tracked files, the head of README.md, the build files present and the check command.
func Survey(ctx context.Context, root string, checkCmd string) (string, error) {
	out, err := gitx.Run(ctx, root, "ls-files")
	if err != nil {
		return "", fmt.Errorf("survey: list tracked files: %w", err)
	}
	var files []string
	for _, f := range strings.Split(out, "\n") {
		if f != "" {
			files = append(files, f)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Tracked files (%d)\n", len(files))
	shown := files
	if len(shown) > maxSurveyFiles {
		shown = shown[:maxSurveyFiles]
	}
	for _, f := range shown {
		fmt.Fprintln(&b, f)
	}
	if n := len(files) - len(shown); n > 0 {
		fmt.Fprintf(&b, "... and %d more files not listed\n", n)
	}
	if len(files) == 0 {
		fmt.Fprintln(&b, "(no tracked files)")
	}

	fmt.Fprintln(&b, "\n## Build files at the root")
	var present []string
	for _, name := range buildFiles {
		if st, err := os.Stat(filepath.Join(root, name)); err == nil && !st.IsDir() {
			present = append(present, name)
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("survey: %w", err)
		}
	}
	if len(present) == 0 {
		fmt.Fprintln(&b, "(none)")
	} else {
		fmt.Fprintln(&b, strings.Join(present, ", "))
	}

	fmt.Fprintln(&b, "\n## Check command")
	if strings.TrimSpace(checkCmd) == "" {
		fmt.Fprintln(&b, surveyNoChecker)
	} else {
		fmt.Fprintln(&b, checkCmd)
	}

	data, err := os.ReadFile(filepath.Join(root, "README.md"))
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return "", fmt.Errorf("survey: read README.md: %w", err)
	default:
		lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
		fmt.Fprintf(&b, "\n## README.md (first %d lines)\n", maxReadmeLines)
		if len(lines) > maxReadmeLines {
			lines = lines[:maxReadmeLines]
		}
		fmt.Fprintln(&b, strings.Join(lines, "\n"))
	}
	return b.String(), nil
}

// PlanSchema is the JSON Schema of the plan format of internal/plan.
var PlanSchema = json.RawMessage(`{
  "type": "object",
  "additionalProperties": false,
  "required": ["goal", "assumptions", "tasks"],
  "properties": {
    "goal": {"type": "string", "minLength": 1},
    "assumptions": {"type": "array", "items": {"type": "string"}},
    "tasks": {
      "type": "array",
      "minItems": 1,
      "maxItems": 20,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["id", "title", "kind", "spec", "acceptance", "checks", "owns", "depends_on", "size", "complexity", "complexity_reason"],
        "properties": {
          "id": {"type": "string", "pattern": "^[a-z0-9][a-z0-9-]{0,62}$"},
          "title": {"type": "string", "minLength": 1},
          "kind": {"type": "string", "enum": ["implement", "docs", "test"]},
          "spec": {"type": "string", "minLength": 1},
          "acceptance": {"type": "array", "minItems": 1, "items": {"type": "string"}},
          "checks": {"type": "array", "items": {"type": "string"}},
          "owns": {"type": "array", "items": {"type": "string"}},
          "depends_on": {"type": "array", "items": {"type": "string"}},
          "size": {"type": "string", "enum": ["S", "M"]},
          "complexity": {"type": "string", "enum": ["low", "medium", "high"]},
          "complexity_reason": {"type": "string", "minLength": 1}
        }
      }
    }
  }
}`)

// Prompt returns the planner's instructions for goal. When problems is not empty, the
// previous plan was invalid and the prompt asks for a corrected one.
func Prompt(goal, survey string, problems []string) string {
	return PromptFor(goal, survey, problems, Toolchain{})
}

// Toolchain is what the planner prompt says about the project's tools.
type Toolchain struct {
	// NarrowCheck (config narrow_check) is an example of a narrow task check; empty means
	// the prompt names no tool.
	NarrowCheck string
}

// PromptFor is Prompt for a project with toolchain tc: a set NarrowCheck is shown as an
// example of a narrow task check.
func PromptFor(goal, survey string, problems []string, tc Toolchain) string {
	var b strings.Builder
	b.WriteString(`You are the planner. Break the goal below into a plan of tasks that coding agents will
implement one at a time, each on its own branch, each reviewed independently.

Rules for the plan:
- 1 to 20 tasks; prefer size S (small), and use M (medium) only for a change that cannot be
  split into S tasks that each pass the gate on their own.
- One concern per task: a new mechanism, its wiring into a caller, and end-to-end tests that
  exercise several pieces are separate tasks. The e2e test task depends only on the tasks whose
  features it tests, never on another e2e or test task.
- A task's own tests go in the task itself, or in a test task that depends only on the feature
  it tests.
- A task rated complexity high is size S: split concurrency, crash-recovery and cross-cutting
  state work into the smallest steps that each pass the gate (e.g. a store method with its
  unit tests and the existing tests its change breaks; then the code that calls it; then the
  e2e test).
- A task's acceptance criteria are about one change; more than 6 acceptance items means it
  should be split. A task that is M with complexity high, or has more than 6 acceptance items,
  is flagged as too big and sent back to be split.
- size is the amount of code; complexity is how hard the change is to get right. Rate each
  task's complexity as "high", "medium" or "low".
  Concurrency, crash recovery, security and cross-cutting state are high.
  Ordinary feature logic is medium.
  Docs, text-only changes and mechanical renames are low.
- complexity_reason is one short line saying why (e.g. "concurrency and crash recovery",
  "text only").
- Do not set a model for any task; the operator chooses it.
- kind is "implement", "docs" or "test".
- id is short kebab-case (lowercase letters, digits, dashes), unique in the plan.
- spec says exactly what to build; acceptance lists criteria a reviewer can check one by one.
- checks are shell commands run from the repository root that must pass when the task is done.
  Every implement task has at least one check.
- Task checks must be narrow. The gate already runs the project's check command (check_cmd)
  over everything, so never repeat it as a task check. Each task check must exercise only that
  task's own tests (one test or one small package or module), never a whole suite.
` + narrowCheckRule(tc.NarrowCheck) + `- A task check that matches broad_checks while check_cmd matches covering_checks is flagged as
  a broad check and sent back to be narrowed.
- Test tasks must use injected millisecond polling intervals (fast polling); never production
  default intervals or sleeps to wait for state.
- owns lists the exact files a task changes (e.g. "internal/foo/bar.go", "internal/foo/bar_test.go", "README.md"); never package-wide globs such as internal/tui/*_test.go or internal/foo/**, unless the task creates that package alone. A broad glob makes every other task in that package wait.
- Tasks that would own the same files can only run one after another; make them one task, or give each task its own files (one file per part, with a small first task that defines the shared types so the rest run in parallel on it).
- depends_on is only for a task that needs another task's code, never for ordering. A test
  task never depends on another test task ("tests after tests" is wrong), and an e2e test
  never depends on another e2e test. Leave depends_on empty otherwise.
- Prefer tasks that can run in parallel: a wide plan has many tasks side by side, not one long
  chain. Chain tasks with depends_on only when one needs the other's code. A plan whose
  longest dependency chain is much longer than needed is flagged with a deep-chain warning
  that prints the chain; shorten it by removing dependencies that are not needed.
- Also, whatever the two rules above say: when a task's tests exercise a command or behaviour
  that another task in the plan changes, make it depend on that task, even if they share no
  files.
- Tasks that change a shared contract (how something is opened, published or reported) come
  before the tasks that rely on that behaviour, and those tasks depend on them.
- Tasks that can run in parallel must not own test files of the same Go package or Gradle
  module: put the tests of one package or module in one test task, or in tasks that own
  different packages. Never chain test tasks to separate them.
- A task that changes behaviour also updates the existing tests that the change breaks, in the
  same task. It owns those test files, even when they are in another package (for example a
  change to internal/needs that breaks a test in internal/tui). The change cannot pass the full
  suite without them, so never leave them to a dependent or parallel task.
- When a task changes an output format (a log line, a printed message, an error text, JSON
  fields), search the repository's tests for that output (the format string or a distinctive
  part of it). Add the matching test files to the task's owns, as the rule above says. Matching
  tests outside the goal belong to the task.
- A task that adds or changes a --json field, a config key or other pinned output owns the golden or doc file that pins it (for example a testdata/*.golden file or docs/CONFIG.md); never leave it to a later task.
- When a task's new tests call code in files another task of the plan owns or changes (for example a hook document builder or a store method), make the task depend on that task, even if they share no files.
- Test helpers added to a package shared with sibling tasks get a task-specific prefix, to
  avoid clashing declarations; say so in the spec of each such task.
- Put tests that span several tasks' features in their own test task that depends on those
  tasks, so the feature tasks stay independent. This is about new tests only; existing tests
  that a change breaks stay with that change (see the rule about behaviour changes above).
- When two tasks need the same file, split the work by file where possible. Two tasks that
  both edit the same file must never be independent: one must depend on the other.
- Tasks that do not depend on each other own disjoint files where possible, so they can run
  in parallel.
- assumptions lists what you assumed where the goal is ambiguous.
- goal restates the goal in one line.

You may read the repository with the Read, Glob and Grep tools. Do not change anything.
Answer only with the plan as JSON matching the schema.

# Goal
`)
	b.WriteString(strings.TrimSpace(goal))
	b.WriteString("\n\n# Repository survey\n")
	b.WriteString(strings.TrimSpace(survey))
	b.WriteString("\n")
	if len(problems) > 0 {
		b.WriteString("\n# Problems in your previous plan\nYour previous plan was rejected. Fix every problem below and return the corrected plan:\n")
		for _, p := range problems {
			fmt.Fprintf(&b, "- %s\n", p)
		}
	}
	return b.String()
}

// Options configure Generate.
type Options struct {
	Runner         runner.Runner
	Goal           string
	Root           string // repository root; the planner runs here
	CheckCmd       string
	NarrowCheck    string // config narrow_check, shown in the prompt as an example; "" for none
	Model          string
	Budget         budget.Limits // per agent call
	Count          budget.Count
	LogDir         string
	ProtectedPaths []string
	Env            []string
	TmpDir         string        // the planner agent's TMPDIR, outside the repository
	Timeout        time.Duration // per agent call; 0 means no limit
	Log            io.Writer     // progress messages, e.g. a retry; nil means os.Stderr
	// PlanRules are the project's covering_checks, broad_checks and narrow_check. A valid
	// plan with broad task checks under them goes back to the planner once to be narrowed;
	// the zero value never triggers a broad-check revision.
	PlanRules plan.Toolchain
	// ReapGrace and ReapPoll control how processes a run left behind are stopped; zero means
	// host.ReapGrace and host.ReapPoll.
	ReapGrace time.Duration
	ReapPoll  time.Duration
	// GroupSampleInterval is how often the planner's process groups are sampled while it
	// runs; 0 means host.GroupSampleInterval.
	GroupSampleInterval time.Duration
	// onGroupSeen, when set, is called for each new process group seen under the planner.
	onGroupSeen func(pgid int)
	// startGroupWatch and reapGroups replace host.StartGroupWatch and host.ReapAttemptGroups in
	// tests when set.
	startGroupWatch func(rootPID int, interval time.Duration, onGroup func(int, time.Time), onErr func(error)) *host.GroupWatch
	reapGroups      func(pgids []int, since time.Time, marker string, rootPID int, grace, poll time.Duration) ([]host.Leftover, error)
	// withTimeout replaces context.WithTimeout for each call's Timeout in tests when set.
	withTimeout func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc)
}

func (o Options) logWriter() io.Writer {
	if o.Log == nil {
		return os.Stderr
	}
	return o.Log
}

// Result is what Generate produced.
type Result struct {
	Plan  plan.Plan
	Raw   json.RawMessage // the last plan the agent returned
	Usage budget.Usage    // total over all calls
	Calls int
	// Revision is the outcome of the broad-check revision: RevisionNone, RevisionKept or
	// RevisionRejected.
	Revision string
	// RevisionProblems are the revised plan's validation problems or the revision call's
	// error when Revision is RevisionRejected.
	RevisionProblems []string
}

// InvalidPlanError reports a plan that was still invalid after the retry.
type InvalidPlanError struct {
	Problems []string
}

func (e *InvalidPlanError) Error() string {
	return "the planner's plan is invalid after a retry:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// RateLimitedError reports a planner call that hit the account's usage limit.
type RateLimitedError struct {
	LimitType string    // e.g. five_hour; "" when unknown
	ResetsAt  time.Time // zero when unknown
	now       time.Time
}

func (e *RateLimitedError) Error() string {
	what := "a usage limit was reached"
	if e.LimitType != "" {
		what = "the " + e.LimitType + " usage limit was reached"
	}
	if e.ResetsAt.IsZero() {
		return "planner stopped: rate limited: " + what + "; the reset time is unknown; run `mill plan` again later"
	}
	t, now := e.ResetsAt.Local(), e.now.Local()
	at := t.Format("Jan 2 15:04")
	if t.Year() == now.Year() && t.YearDay() == now.YearDay() {
		at = t.Format("15:04")
	}
	return "planner stopped: rate limited: " + what + "; resets at " + at + "; run `mill plan` again after that"
}

// Generate asks the planner agent for a plan and validates it. An invalid plan goes back to
// the agent once with its problems (PL4). When the second plan is invalid too, the error is
// an *InvalidPlanError and Result.Raw holds the last plan.
func Generate(ctx context.Context, o Options) (Result, error) {
	var res Result
	survey, err := Survey(ctx, o.Root, o.CheckCmd)
	if err != nil {
		return res, err
	}
	var problems []string
	for call := 1; call <= 2; call++ {
		logDir := ""
		if o.LogDir != "" {
			logDir = filepath.Join(o.LogDir, fmt.Sprintf("call%d", call))
			if err := os.MkdirAll(logDir, 0o755); err != nil {
				return res, err
			}
		}
		prompt := PromptFor(o.Goal, survey, problems, Toolchain{NarrowCheck: o.NarrowCheck})
		out, usage, err := runOnce(ctx, o, call, prompt, logDir)
		res.Calls++
		res.Usage = res.Usage.Add(usage)
		var te *transientError
		if errors.As(err, &te) {
			fmt.Fprintf(o.logWriter(), "planner: %s; retrying\n", te.msg)
			// The retry logs beside the failed run so that run's logs survive.
			if logDir != "" {
				logDir += "-retry"
				if err := os.MkdirAll(logDir, 0o755); err != nil {
					return res, err
				}
			}
			out, usage, err = runOnce(ctx, o, call, prompt, logDir)
			res.Calls++
			res.Usage = res.Usage.Add(usage)
			if errors.As(err, &te) {
				return res, fmt.Errorf("planner failed twice with a transient API error: %s; wait a few minutes and run `mill plan` again", te.msg)
			}
		}
		if err != nil {
			return res, err
		}
		res.Raw = out
		p, perr := plan.Parse(out)
		if perr == nil {
			perr = p.Validate(plan.Options{})
		}
		if perr == nil {
			res.Plan = p
			return revise(ctx, o, survey, res)
		}
		problems = problemList(perr)
	}
	return res, &InvalidPlanError{Problems: problems}
}

// revise sends res.Plan back to the planner once when it has broad task checks under
// o.PlanRules, parallel tasks owning test files of the same package, or tasks that are too
// big (size M with complexity high, or too many acceptance items), or a golden file owned by a
// task that depends on a task changing the package it pins, or a deep dependency chain (two
// or more levels longer than it needs to be). It is one revision call: a
// valid revised plan replaces the first even if it is still too big or too deep; an invalid or
// failed revision keeps it.
// Only a cancelled ctx is an error.
func revise(ctx context.Context, o Options, survey string, res Result) (Result, error) {
	warnings := append(res.Plan.BroadCheckWarnings(o.CheckCmd, o.PlanRules), res.Plan.ParallelTestPackageWarnings()...)
	warnings = append(warnings, res.Plan.TooBigTaskWarnings()...)
	warnings = append(warnings, res.Plan.GoldenOwnerWarnings()...)
	warnings = append(warnings, res.Plan.DeepChainWarnings()...)
	if len(warnings) == 0 {
		return res, nil
	}
	logDir := ""
	if o.LogDir != "" {
		logDir = filepath.Join(o.LogDir, "revise")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			return res, err
		}
	}
	prompt := revisePrompt(o.Goal, survey, res.Raw, warnings, o.PlanRules.NarrowCheck)
	out, usage, err := runOnce(ctx, o, res.Calls+1, prompt, logDir)
	res.Calls++
	res.Usage = res.Usage.Add(usage)
	if err != nil {
		if ctx.Err() != nil {
			return res, err
		}
		res.Revision = RevisionRejected
		res.RevisionProblems = []string{err.Error()}
		fmt.Fprintf(o.logWriter(), "planner: revising the plan's warnings failed: %v; keeping the first plan\n", err)
		return res, nil
	}
	p, perr := plan.Parse(out)
	if perr == nil {
		perr = p.Validate(plan.Options{})
	}
	if perr != nil {
		res.Revision = RevisionRejected
		res.RevisionProblems = problemList(perr)
		fmt.Fprintf(o.logWriter(), "planner: the revised plan is invalid: %s; keeping the first plan\n", strings.Join(res.RevisionProblems, "; "))
		return res, nil
	}
	res.Plan = p
	res.Raw = out
	res.Revision = RevisionKept
	return res, nil
}

// transientError reports a planner run that ended with runner.StatusTransient.
type transientError struct{ msg string }

func (e *transientError) Error() string { return "planner transient: " + e.msg }

// runOnce runs the planner agent once, stopping it when it crosses the budget.
// A call that outlives o.Timeout is cancelled and reported as a timeout.
func runOnce(ctx context.Context, o Options, call int, promptText, logDir string) (json.RawMessage, budget.Usage, error) {
	var rctx context.Context
	var cancel context.CancelFunc
	if o.Timeout > 0 {
		withTimeout := context.WithTimeout
		if o.withTimeout != nil {
			withTimeout = o.withTimeout
		}
		rctx, cancel = withTimeout(ctx, o.Timeout)
	} else {
		rctx, cancel = context.WithCancel(ctx)
	}
	defer cancel()
	var mu sync.Mutex
	var spent budget.Usage
	var over string
	marker := host.NewMarker("plan")
	var watches []*host.GroupWatch
	var pids []int
	startWatch := host.StartGroupWatch
	if o.startGroupWatch != nil {
		startWatch = o.startGroupWatch
	}
	onStart := func(st runner.Started) {
		w := startWatch(st.PID, o.GroupSampleInterval, func(pgid int, _ time.Time) {
			if o.onGroupSeen != nil {
				o.onGroupSeen(pgid)
			}
		}, func(err error) {
			fmt.Fprintf(o.logWriter(), "planner: warning: could not sample the planner's process groups: %v\n", err)
		})
		mu.Lock()
		watches = append(watches, w)
		pids = append(pids, st.PID)
		mu.Unlock()
	}
	res, err := o.Runner.Run(rctx, runner.Request{
		Role: runner.RolePlanner, Prompt: promptText, Dir: o.Root, Schema: PlanSchema,
		Tools: append([]string(nil), Tools...), Model: o.Model, Budget: o.Budget, Count: o.Count,
		Name: "planner", LogDir: logDir, ProtectedPaths: o.ProtectedPaths, Env: host.WithMarker(o.Env, marker),
		TmpDir: o.TmpDir, OnStart: onStart,
		OnUsage: func(d budget.Usage) {
			mu.Lock()
			defer mu.Unlock()
			spent = spent.Add(d)
			if exceeded, why := budget.Exceeded(spent, o.Budget, o.Count); exceeded && over == "" {
				over = why
				cancel()
			}
		},
	})
	// Read before reaping, which takes time that does not count against the call's timeout.
	timedOut := o.Timeout > 0 && ctx.Err() == nil && errors.Is(rctx.Err(), context.DeadlineExceeded)
	mu.Lock()
	started := append([]*host.GroupWatch(nil), watches...)
	startedPIDs := append([]int(nil), pids...)
	mu.Unlock()
	watched := make([]watchedGroups, 0, len(started))
	for i, w := range started {
		watched = append(watched, watchedGroups{rootPID: startedPIDs[i], groups: w.Stop(), since: w.Since()})
	}
	// Whatever the outcome, nothing the planner started may outlive its run.
	reapLeftovers(o, marker, watched)
	mu.Lock()
	overReason := over
	mu.Unlock()
	if timedOut && overReason == "" {
		return nil, res.Usage, fmt.Errorf("the planner timed out after %s on call %d; raise runner.attempt_timeout in the mill config to give it more time", o.Timeout, call)
	}
	if err != nil {
		return nil, res.Usage, fmt.Errorf("planner run: %w", err)
	}
	switch {
	case res.Status == runner.StatusOK:
	case res.Status == runner.StatusBudgetExceeded:
		return nil, res.Usage, fmt.Errorf("planner stopped: budget exceeded: %s", res.Error)
	case res.Status == runner.StatusAuth:
		name := o.Runner.Name()
		return nil, res.Usage, fmt.Errorf("planner stopped: the %s login expired: %s, then run `mill plan` again", name, runner.AuthHint(name))
	case res.Status == runner.StatusRateLimited:
		return nil, res.Usage, &RateLimitedError{LimitType: res.LimitType, ResetsAt: res.ResetsAt, now: time.Now()}
	case overReason != "":
		return nil, res.Usage, fmt.Errorf("planner stopped: budget exceeded: %s", overReason)
	case res.Status == runner.StatusTransient:
		return nil, res.Usage, &transientError{msg: res.Error}
	default:
		return nil, res.Usage, fmt.Errorf("planner %s: %s", res.Status, res.Error)
	}
	if logDir != "" && len(res.Output) > 0 {
		if err := os.WriteFile(filepath.Join(logDir, "planner.output.json"), res.Output, 0o644); err != nil {
			return nil, res.Usage, err
		}
	}
	return res.Output, res.Usage, nil
}

// watchedGroups is what one group watch saw: the process groups sampled below the agent
// process rootPID, and when the watch started.
type watchedGroups struct {
	rootPID int
	groups  []int
	since   time.Time
}

// reapLeftovers stops the processes still carrying marker and, in the groups each watch
// saw, those of this run (marker or descent from the watch's agent pid), and logs what it did.
func reapLeftovers(o Options, marker string, watched []watchedGroups) {
	grace, poll := o.ReapGrace, o.ReapPoll
	if grace == 0 {
		grace = host.ReapGrace
	}
	if poll == 0 {
		poll = host.ReapPoll
	}
	var killed []host.Leftover
	marked, err := host.ReapMarked(marker, grace, poll)
	if err != nil {
		fmt.Fprintf(o.logWriter(), "planner: warning: could not check for leftover processes: %v; stop them by hand\n", err)
	} else {
		killed = marked
	}
	reap := host.ReapAttemptGroups
	if o.reapGroups != nil {
		reap = o.reapGroups
	}
	for _, wg := range watched {
		if len(wg.groups) == 0 {
			continue
		}
		grouped, err := reap(wg.groups, wg.since, marker, wg.rootPID, grace, poll)
		if err != nil {
			fmt.Fprintf(o.logWriter(), "planner: warning: could not check the planner's process groups for leftover processes: %v; stop them by hand\n", err)
		} else {
			killed = host.MergeLeftovers(killed, grouped)
		}
	}
	if len(killed) > 0 {
		fmt.Fprintf(o.logWriter(), "planner: killed %d leftover process(es) started by the planner: %s\n", len(killed), host.FormatLeftovers(killed))
	}
}

func problemList(err error) []string {
	var out []string
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			out = append(out, e.Error())
		}
		return out
	}
	return []string{err.Error()}
}

// narrowCheckRule is the line that shows narrowCheck as an example, "" when it is empty.
func narrowCheckRule(narrowCheck string) string {
	narrowCheck = strings.TrimSpace(narrowCheck)
	if narrowCheck == "" {
		return ""
	}
	return "  Example of a narrow check: `" + narrowCheck + "`\n"
}
