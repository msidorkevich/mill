package gate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/store"
)

// Triage asks Check to triage a failed gate: a flaky command passes on a re-run (Rerun); a
// command that also fails on the task's starting point is not the task's fault (CheckBase).
// A command no host could start never ran: it is neither re-run nor checked on the starting
// point, and never counted as flaky. A command skipped because a task check failed (see
// Options.NarrowFirst) is neither re-run nor run on the starting point either: it runs, in the
// same slot, only when every failing task check passes on a re-run, and is then triaged like
// any other command.
type Triage struct {
	Rerun     bool // gate_rerun: re-run the failed commands
	CheckBase bool // gate_check_base: run the still failing commands on the starting point
	// BaseDir creates a temporary worktree at the task's starting point and returns its
	// directory and a cleanup that removes it. Check calls cleanup (when non-nil) on every
	// path, even when err is set. An error means the commands cannot be checked on the
	// starting point; it ends up in TriageOutcome.BaseErr. Required when CheckBase is set.
	BaseDir func(ctx context.Context) (dir string, cleanup func(), err error)
	// OnFlaky is called right after the re-runs when some commands were flaky (failed once,
	// then passed), with what they were: TriageOutcome's Flaky, FlakyTests and FlakyRuns of
	// these re-runs. An error ends Check.
	OnFlaky func(flaky []string, flakyTests map[string][]string, runs []FlakyRun) error
	// Narrow (rerun) says how to run only a failed command's failing tests: the re-runs and
	// the run on the starting point run them alone when they are known (see NarrowCommand),
	// and the whole command otherwise. Nil means whole commands.
	Narrow *config.RerunRule
}

// TriageOutcome is what triage found. When ctx was done during triage the outcome is
// partial and means nothing; the caller checks ctx.
type TriageOutcome struct {
	Gate       Result              // the gate with re-run results folded in
	Flaky      []string            // commands that failed once and passed on a re-run
	FlakyTests map[string][]string // flaky tests, per flaky command whose tests are known
	FlakyRuns  []FlakyRun          // the first, failed run of each command in Flaky, in its order
	// Load holds the commands whose first run timed out or was killed by a signal, naming no
	// failing test, or failed only in packages whose go test binary ran past its -timeout,
	// and that passed on a re-run: the machine's load, not flaky.
	Load []string
	// ThirdRun holds the commands whose first two runs failed on different tests, so that a
	// third run decided whether they are flaky.
	ThirdRun []string
	// Failed holds the indexes into Gate.Commands of the commands that ran and still fail
	// after the re-runs; Unstarted those no host could start.
	Failed    []int
	Unstarted []int
	// RealTests holds, per index into Gate.Commands, the Go tests that failed in two of
	// three runs of a command whose first two runs failed on different tests. Only they are
	// the command's failures.
	RealTests map[int][]string
	// Base is the run of the Failed commands on the starting point: Base.Commands[k] is
	// Failed[k]. It is set only when CheckBase is set, commands still failed and they could
	// run there (BaseErr is nil).
	Base Result
	// BaseErr says why the commands could not be run on the starting point, so their
	// results there say nothing.
	BaseErr error
	// TestComparisons holds, per index into Gate.Commands, the comparison of the failing tests
	// of a command that fails on the head and on the starting point, each read from its test
	// reports or its log (see FailedTests).
	TestComparisons map[int]TestComparison
	// EnvMissing is set when a failed command could not run a program because the gate's
	// environment does not have it on PATH (see envMissing). Such a failure is the
	// environment's, not the task's: triage stops there, with no re-run and no run on the
	// starting point.
	EnvMissing *EnvMissing
}

// FlakyRun is the first run of a flaky command, which failed.
type FlakyRun struct {
	Cmd string // the gate command
	// Tests names the command's flaky tests: those that failed in the first run, or, when the
	// first two runs failed on different tests, those of every run. Empty when they are not
	// known: the command is then flaky as a whole.
	Tests []string
	// Failed holds the tests that failed in the first run, as NarrowCommand takes them.
	Failed  []TestCase
	LogPath string // the first run's log
	Tail    string // last lines of the first run's output
}

// newFlakyRun describes the flaky command whose first run was first, with its flaky tests.
func newFlakyRun(first CmdResult, tests []string) FlakyRun {
	cases, _ := failedCases(first) // none when they cannot be read
	cases = slices.DeleteFunc(cases, func(tc TestCase) bool { return tc.Name == "" })
	return FlakyRun{Cmd: first.Cmd, Tests: tests, Failed: cases, LogPath: first.LogPath, Tail: first.Tail}
}

// namedFailedTests returns the failing tests of a command's run (see FailedTests) without
// package failures, which are not tests. It is empty when they cannot be read.
func namedFailedTests(c CmdResult) []string {
	keys, _, err := FailedTests(c)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(keys, func(k string) bool { return strings.HasPrefix(k, goPkgKey) })
}

// loadFailure reports whether the failed run c says nothing about the command itself: it
// timed out or was killed by a signal, and names no failing test; or every failure of it is
// in a package whose go test binary ran out of its -timeout (goTestDeadline).
func loadFailure(c CmdResult) bool {
	stopped := strings.HasPrefix(c.Error, "timed out after") || c.Error == "killed by a signal"
	if stopped && len(namedFailedTests(c)) == 0 {
		return true
	}
	deadline := goTestDeadline(c)
	if len(deadline) == 0 {
		return false
	}
	cases, ok := goTestCases(c)
	if !ok {
		// The failures' packages are not known: a failure elsewhere cannot be ruled out.
		return false
	}
	return !slices.ContainsFunc(cases, func(tc TestCase) bool { return !deadline[tc.Package] })
}

// flakyFailedTests returns the failing tests of the flaky run c (see namedFailedTests)
// without the casualties of a go test deadline: tests that failed only in packages whose
// binary ran out of its -timeout.
func flakyFailedTests(c CmdResult) []string {
	tests := namedFailedTests(c)
	deadline := goTestDeadline(c)
	if len(deadline) == 0 {
		return tests
	}
	cases, ok := goTestCases(c)
	if !ok {
		return tests
	}
	return slices.DeleteFunc(tests, func(name string) bool {
		casualty := false
		for _, tc := range cases {
			if tc.Name != name {
				continue
			}
			if !deadline[tc.Package] {
				return false
			}
			casualty = true
		}
		return casualty
	})
}

// goTestTimedOut is the panic a go test binary ends with when it runs past its -timeout.
const goTestTimedOut = "panic: test timed out after"

// goTestDeadline returns the packages of the run c whose go test binary ran past its
// -timeout, as its log (the package's FAIL line after the panic) or its go test -json reports
// (the Package of the panic's output) say; nil when there are none. Every test of such a
// package that failed is a casualty of the deadline: the binary killed those still running,
// and a test waiting with testenv.HangContext or Eventually fails on purpose shortly before
// it. The run says nothing about those tests, only that the package took longer than its
// limit on a loaded machine. Tests of other packages are not covered.
func goTestDeadline(c CmdResult) map[string]bool {
	var out map[string]bool
	add := func(pkg string) {
		if out == nil {
			out = map[string]bool{}
		}
		out[pkg] = true
	}
	if b, err := os.ReadFile(c.LogPath); c.LogPath != "" && err == nil {
		for _, tc := range goTestLogCases(string(b)) {
			if tc.timedOut {
				add(tc.Package)
			}
		}
	}
	if c.ReportDir == "" {
		return out
	}
	reports, err := filepath.Glob(filepath.Join(c.ReportDir, "*.json"))
	if err != nil {
		return out
	}
	for _, p := range reports {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			var ev goTestEvent
			if !strings.Contains(line, goTestTimedOut) || json.Unmarshal([]byte(line), &ev) != nil {
				continue
			}
			if ev.Package != "" && strings.Contains(ev.Output, goTestTimedOut) {
				add(ev.Package)
			}
		}
	}
	return out
}

// goTestCases returns the failures of the run c with their packages: from its test reports
// when it wrote any, from the go test text in its log otherwise. ok is false when they cannot
// be read, none failed, or a failure's package is not known.
func goTestCases(c CmdResult) ([]TestCase, bool) {
	var cases []TestCase
	if c.Tests != nil {
		cases = slices.Clone(c.Tests.Failed)
	} else {
		b, err := os.ReadFile(c.LogPath)
		if err != nil {
			return nil, false
		}
		for _, tc := range goTestLogCases(string(b)) {
			cases = append(cases, tc.TestCase)
		}
	}
	unknown := slices.ContainsFunc(cases, func(tc TestCase) bool { return tc.Package == "" })
	return cases, len(cases) > 0 && !unknown
}

// goTestLogCase is a failure read from go test text output.
type goTestLogCase struct {
	TestCase
	timedOut bool // the package's binary ran past its -timeout
}

// goTestLogCases returns the failures in go test text output: each failing test, with the
// package of the FAIL line that ends its block, and each package that failed without a
// failing test of its own, without a Name. A failing test that no package line follows has no
// Package.
func goTestLogCases(output string) []goTestLogCase {
	var out []goTestLogCase
	var pending []string // failing tests since the last package result line
	timedOut := false
	for _, line := range strings.Split(output, "\n") {
		if m := goFailedTest.FindStringSubmatch(line); m != nil {
			pending = append(pending, m[1])
		} else if strings.HasPrefix(line, goTestTimedOut) {
			timedOut = true
		} else if m := goFailedPkg.FindStringSubmatch(line); m != nil {
			if len(pending) == 0 {
				out = append(out, goTestLogCase{TestCase{Package: m[1]}, timedOut})
			}
			for _, name := range pending {
				out = append(out, goTestLogCase{TestCase{Package: m[1], Name: name}, timedOut})
			}
			pending, timedOut = nil, false
		} else if goPassedPkg.MatchString(line) {
			pending, timedOut = nil, false
		}
	}
	for _, name := range pending {
		out = append(out, goTestLogCase{TestCase: TestCase{Name: name}})
	}
	return out
}

// flakyTestsByCmd returns the tests of runs per command, for the commands whose tests are
// known; nil when there are none.
func flakyTestsByCmd(runs []FlakyRun) map[string][]string {
	var out map[string][]string
	for _, r := range runs {
		if len(r.Tests) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		all := append(slices.Clone(out[r.Cmd]), r.Tests...)
		slices.Sort(all)
		out[r.Cmd] = slices.Compact(all)
	}
	return out
}

// flakyTailLines caps the output tail of a flaky command's first run in a gate-flaky event.
const flakyTailLines = 20

// FlakyEventRuns returns runs as the gate-flaky event records them.
func FlakyEventRuns(runs []FlakyRun) []store.GateFlakyRun {
	out := make([]store.GateFlakyRun, len(runs))
	for i, r := range runs {
		lines := strings.Split(r.Tail, "\n")
		if len(lines) > flakyTailLines {
			lines = lines[len(lines)-flakyTailLines:]
		}
		out[i] = store.GateFlakyRun{Command: r.Cmd, Log: r.LogPath, Tail: strings.Join(lines, "\n")}
	}
	return out
}

// EnvMissing describes a gate command that failed because a program it runs is not on the
// PATH of the gate.
type EnvMissing struct {
	Cmd      string   // the gate command
	Program  string   // the program that was not found
	PathHead []string // the first entries of the PATH the command ran with
}

// envPathHead is how many PATH entries EnvMissing.PathHead keeps.
const envPathHead = 3

var (
	// sh/bash: "sh: gotool: command not found"; zsh: "zsh: command not found: gotool".
	notFoundBefore = regexp.MustCompile(`(?m)([^\s:]+):\s*command not found\s*$`)
	notFoundAfter  = regexp.MustCompile(`(?m)command not found:\s*(\S+)\s*$`)
	// dash and busybox: "sh: 1: gotool: not found".
	notFoundShort = regexp.MustCompile(`(?m)([^\s:]+):\s*not found\s*$`)
)

// envMissing reports whether the failed command c could not run a program: it exited 127,
// or its output tail says `command not found` or `<word>: not found`. env is the
// environment it ran with.
func envMissing(c CmdResult, env []string) (*EnvMissing, bool) {
	prog := ""
	for _, re := range []*regexp.Regexp{notFoundBefore, notFoundAfter, notFoundShort} {
		if m := re.FindStringSubmatch(c.Tail); m != nil {
			prog = m[1]
			break
		}
	}
	if prog == "" && !strings.Contains(c.Tail, "command not found") && c.Exit != 127 {
		return nil, false
	}
	if prog == "" {
		prog = CommandProgram(c.Cmd)
	}
	return &EnvMissing{Cmd: c.Cmd, Program: prog, PathHead: pathHead(env)}, true
}

// CommandProgram returns the first word of the shell command cmd after its leading
// NAME=value assignments, or "" when there is none.
func CommandProgram(cmd string) string {
	for _, w := range strings.Fields(cmd) {
		if name, _, ok := strings.Cut(w, "="); ok && isEnvName(name) {
			continue
		}
		return w
	}
	return ""
}

func isEnvName(s string) bool {
	if s == "" {
		return false
	}
	for i, r := range s {
		if r == '_' || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (i > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return true
}

// pathHead returns the first envPathHead non-empty entries of env's PATH.
func pathHead(env []string) []string {
	var path string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			path = v
		}
	}
	var out []string
	for _, e := range filepath.SplitList(path) {
		if e == "" {
			continue
		}
		out = append(out, e)
		if len(out) == envPathHead {
			break
		}
	}
	return out
}

// TestComparison is the failing tests of one gate command on the task's head and on its
// starting point.
type TestComparison struct {
	Head, Base         []string
	HeadOnly, BaseOnly []string
	Shared             []string
}

// triage decides what the failed gate g means. It runs inside the gate slot the caller
// holds for the gate, so its re-runs take turns with other gates too. Leftovers of its
// runs are recorded with steps "triage rerun", "triage rerun 2" and "triage base".
func triage(ctx context.Context, tr *Triage, opts Options, leftovers LeftoverRecorder, g Result) (TriageOutcome, error) {
	out := TriageOutcome{Gate: g}
	var failed []int    // indexes into out.Gate.Commands of commands that ran and failed
	var unstarted []int // indexes of commands no host could start
	var skipped []int   // indexes of commands skipped because a task check failed
	for i, c := range g.Commands {
		switch {
		case c.Skipped:
			skipped = append(skipped, i)
		case c.Passed():
		case c.StartFailed:
			unstarted = append(unstarted, i)
		default:
			failed = append(failed, i)
		}
	}
	out.Failed, out.Unstarted = failed, unstarted
	if len(failed) == 0 {
		return out, nil
	}
	// A command that could not run a program fails on any head: neither a re-run nor a run on
	// the starting point says anything about it.
	env := withExtraEnv(opts.Env, opts.ExtraEnv)
	for _, i := range failed {
		if em, ok := envMissing(g.Commands[i], env); ok {
			out.EnvMissing = em
			return out, nil
		}
	}

	if tr.Rerun {
		ro := opts
		ro.NarrowFirst = 0
		ro.Cmds = narrowCmds(tr.Narrow, g, failed, nil)
		ro.LogDir = filepath.Join(opts.LogDir, "rerun")
		var covered [][]CmdResult
		for _, i := range failed {
			covered = append(covered, []CmdResult{g.Commands[i]})
		}
		var rr Result
		err := AnnounceRerun(ctx, ro, RerunStep(covered), func(ao Options) error {
			rr = restoreCmds(Run(ctx, ao), triageCmdsAt(g, failed))
			return triageLeftovers(ctx, leftovers, "triage rerun", rr)
		})
		if err != nil {
			return out, err
		}
		if ctx.Err() != nil {
			return out, nil
		}
		var still []int
		var disjoint []int            // commands whose two runs failed on different Go tests
		seen := map[int][]string{}    // failing tests of the earlier runs, per disjoint command
		second := map[int]CmdResult{} // the re-run, per disjoint command
		out.Gate.Commands = append([]CmdResult(nil), g.Commands...)
		for k, i := range failed {
			load := loadFailure(g.Commands[i])
			if k < len(rr.Commands) && rr.Commands[k].Passed() {
				out.Gate.Commands[i] = rr.Commands[k]
				if load {
					out.Load = append(out.Load, g.Commands[i].Cmd)
					continue
				}
				out.Flaky = append(out.Flaky, g.Commands[i].Cmd)
				out.FlakyRuns = append(out.FlakyRuns, newFlakyRun(g.Commands[i], flakyFailedTests(g.Commands[i])))
				continue
			}
			// A third run could make a load failure flaky: its failed re-run stands.
			if !load && k < len(rr.Commands) {
				if tests, ok := disjointTests(g.Commands[i], rr.Commands[k]); ok {
					disjoint = append(disjoint, i)
					seen[i] = tests
					second[i] = rr.Commands[k]
					continue
				}
			}
			still = append(still, i)
		}
		if len(disjoint) > 0 {
			// Two runs failing on different tests say nothing yet: a third run decides.
			ro.Cmds = narrowCmds(tr.Narrow, g, disjoint, second)
			ro.LogDir = filepath.Join(opts.LogDir, "rerun2")
			out.ThirdRun = triageCmdsAt(g, disjoint)
			covered = nil
			for _, i := range disjoint {
				covered = append(covered, []CmdResult{g.Commands[i], second[i]})
			}
			var r3 Result
			err := AnnounceRerun(ctx, ro, RerunStep(covered), func(ao Options) error {
				r3 = restoreCmds(Run(ctx, ao), triageCmdsAt(g, disjoint))
				return triageLeftovers(ctx, leftovers, "triage rerun 2", r3)
			})
			if err != nil {
				return out, err
			}
			if ctx.Err() != nil {
				return out, nil
			}
			for k, i := range disjoint {
				if k >= len(r3.Commands) {
					still = append(still, i)
					continue
				}
				c3 := r3.Commands[k]
				if c3.Passed() {
					out.Flaky = append(out.Flaky, c3.Cmd)
					out.FlakyRuns = append(out.FlakyRuns, newFlakyRun(g.Commands[i], seen[i]))
					out.Gate.Commands[i] = c3
					continue
				}
				third, ok, err := FailedTests(c3)
				if err != nil || !ok {
					// The check cannot decide: the command's first failure stands.
					still = append(still, i)
					continue
				}
				out.Gate.Commands[i] = c3
				var real []string // tests failing in two of the three runs
				for _, x := range third {
					if slices.Contains(seen[i], x) {
						real = append(real, x)
					}
				}
				if len(real) == 0 {
					out.Flaky = append(out.Flaky, c3.Cmd)
					all := append(slices.Clone(seen[i]), third...)
					slices.Sort(all)
					out.FlakyRuns = append(out.FlakyRuns, newFlakyRun(g.Commands[i], slices.Compact(all)))
					continue
				}
				if out.RealTests == nil {
					out.RealTests = map[int][]string{}
				}
				out.RealTests[i] = real
				still = append(still, i)
			}
			slices.Sort(still)
		}
		out.FlakyTests = flakyTestsByCmd(out.FlakyRuns)
		if len(out.Flaky) > 0 && tr.OnFlaky != nil {
			if err := tr.OnFlaky(out.Flaky, out.FlakyTests, out.FlakyRuns); err != nil {
				return out, err
			}
		}
		failed = still
		out.Failed = failed
		if len(still) == 0 && len(unstarted) == 0 {
			if len(skipped) > 0 {
				// Every failing task check was flaky: the commands they kept from running run now.
				return triageSkipped(ctx, tr, opts, leftovers, out, skipped)
			}
			out.Gate.Passed, out.Gate.Reason = true, ""
			return out, nil
		}
		out.Gate.Reason = failReason(out.Gate.Commands)
		if len(failed) == 0 {
			return out, nil
		}
	}

	if !tr.CheckBase {
		return out, nil
	}
	base, err := triageRunOnBase(ctx, tr, opts, leftovers, narrowCmds(tr.Narrow, out.Gate, failed, nil), triageCmdsAt(out.Gate, failed))
	if ctx.Err() != nil {
		return out, nil
	}
	var lerr triageLeftoverError
	if errors.As(err, &lerr) {
		return out, lerr.err
	}
	if err != nil {
		out.BaseErr = err
		return out, nil
	}
	out.Base = base
	for k, i := range failed {
		c := out.Gate.Commands[i]
		b := base.Commands[k]
		if b.Passed() {
			continue
		}
		cmp, ok := compareTests(c, b)
		if !ok {
			continue
		}
		if real, restricted := out.RealTests[i]; restricted {
			cmp = restrictHead(cmp, real)
		}
		if out.TestComparisons == nil {
			out.TestComparisons = map[int]TestComparison{}
		}
		out.TestComparisons[i] = cmp
	}
	return out, nil
}

// triageSkipped runs the skipped commands of out.Gate (skipped holds their indexes), each
// logging as gate-<i>.log by its position in the gate, and folds their results into the gate.
// When one of them fails, the folded gate is triaged like any failed gate; the commands found
// flaky or failed by load so far stay in the outcome.
func triageSkipped(ctx context.Context, tr *Triage, opts Options, leftovers LeftoverRecorder, out TriageOutcome, skipped []int) (TriageOutcome, error) {
	cmds := make([]gateCmd, len(skipped))
	for k, i := range skipped {
		cmds[k] = gateCmd{pos: i + 1, cmd: out.Gate.Commands[i].Cmd}
	}
	so := opts
	so.NarrowFirst = 0
	sr := runCmds(ctx, so, cmds)
	if err := triageLeftovers(ctx, leftovers, "triage skipped", sr); err != nil {
		return out, err
	}
	if ctx.Err() != nil {
		return out, nil
	}
	g := out.Gate
	g.Commands = slices.Clone(g.Commands)
	for k, i := range skipped {
		if k < len(sr.Commands) {
			g.Commands[i] = sr.Commands[k]
		}
	}
	g.Passed = !slices.ContainsFunc(g.Commands, func(c CmdResult) bool { return !c.Passed() })
	g.Reason = ""
	if g.Passed {
		out.Gate = g
		return out, nil
	}
	g.Reason = failReason(g.Commands)
	next, err := triage(ctx, tr, opts, leftovers, g)
	next.Flaky = append(slices.Clone(out.Flaky), next.Flaky...)
	next.FlakyRuns = append(slices.Clone(out.FlakyRuns), next.FlakyRuns...)
	next.Load = append(slices.Clone(out.Load), next.Load...)
	next.ThirdRun = append(slices.Clone(out.ThirdRun), next.ThirdRun...)
	next.FlakyTests = flakyTestsByCmd(next.FlakyRuns)
	return next, err
}

// triageLeftoverError marks a failure to record leftovers of the base run, which ends
// Check, unlike a failure to run the commands there.
type triageLeftoverError struct{ err error }

func (e triageLeftoverError) Error() string { return e.err.Error() }

// triageLeftovers records the leftover processes of a triage run, even when ctx is done.
func triageLeftovers(ctx context.Context, leftovers LeftoverRecorder, step string, g Result) error {
	if leftovers == nil {
		return nil
	}
	return leftovers.RecordLeftovers(context.WithoutCancel(ctx), step, g)
}

// triageRunOnBase runs cmds in the temporary worktree at the starting point that
// tr.BaseDir creates, with the gate's environment and timeout, logging under
// <LogDir>/base. orig holds the gate commands cmds stand for (narrowed or not); the result's
// commands carry them. The worktree's cleanup always runs. An error means the commands could
// not be run there, so their results say nothing.
func triageRunOnBase(ctx context.Context, tr *Triage, opts Options, leftovers LeftoverRecorder, cmds, orig []string) (res Result, err error) {
	dir, cleanup, err := tr.BaseDir(ctx)
	if cleanup != nil {
		defer cleanup()
	}
	if err != nil {
		return res, err
	}
	bo := opts
	bo.Dir = dir
	bo.NarrowFirst = 0
	bo.Cmds = cmds
	bo.LogDir = filepath.Join(opts.LogDir, "base")
	res = restoreCmds(Run(ctx, bo), orig)
	if err := triageLeftovers(ctx, leftovers, "triage base", res); err != nil {
		return res, triageLeftoverError{err}
	}
	if len(res.Commands) != len(cmds) {
		return res, fmt.Errorf("ran %d of %d command(s) on the starting point: %s", len(res.Commands), len(cmds), res.Reason)
	}
	for _, c := range res.Commands {
		if c.StartFailed || strings.HasPrefix(c.Error, "could not run") {
			return res, fmt.Errorf("`%s` on the starting point: %s", c.Cmd, c.Error)
		}
	}
	return res, nil
}

// compareTests reads the failing tests of the head and base runs of one command, each from
// its test reports or else its log (see FailedTests). ok is false when either side's
// failures cannot be read or none are found; the caller then compares the whole command.
func compareTests(head, base CmdResult) (TestComparison, bool) {
	headTests, hok, herr := FailedTests(head)
	baseTests, bok, berr := FailedTests(base)
	if herr != nil || berr != nil || !hok || !bok {
		return TestComparison{}, false
	}
	cmp := TestComparison{Head: headTests, Base: baseTests, HeadOnly: []string{}, BaseOnly: []string{}, Shared: []string{}}
	for _, h := range headTests {
		if slices.Contains(baseTests, h) {
			cmp.Shared = append(cmp.Shared, h)
		} else {
			cmp.HeadOnly = append(cmp.HeadOnly, h)
		}
	}
	for _, b := range baseTests {
		if !slices.Contains(headTests, b) {
			cmp.BaseOnly = append(cmp.BaseOnly, b)
		}
	}
	return cmp, true
}

// disjointTests reads the failing tests of two failed runs of one command. ok is true
// only when both runs show failing tests (see FailedTests) and no test failed in both;
// tests is then the failing tests of both runs, sorted.
func disjointTests(first, second CmdResult) (tests []string, ok bool) {
	cmp, ok := compareTests(second, first)
	if !ok || len(cmp.Shared) > 0 {
		return nil, false
	}
	tests = append(slices.Clone(cmp.Head), cmp.Base...)
	slices.Sort(tests)
	return tests, true
}

// restrictHead narrows a head/base comparison to the head's real failing tests.
func restrictHead(cmp TestComparison, real []string) TestComparison {
	out := TestComparison{Head: real, Base: cmp.Base, HeadOnly: []string{}, BaseOnly: []string{}, Shared: []string{}}
	for _, h := range real {
		if slices.Contains(cmp.Base, h) {
			out.Shared = append(out.Shared, h)
		} else {
			out.HeadOnly = append(out.HeadOnly, h)
		}
	}
	for _, b := range cmp.Base {
		if !slices.Contains(real, b) {
			out.BaseOnly = append(out.BaseOnly, b)
		}
	}
	return out
}

// narrowCmds returns, for each index into g.Commands, the command that runs only its failing
// tests (see NarrowCommand), or the whole command when they are not known or rule cannot
// narrow it. The failing tests are those of g's run, plus those of more[i] when set; when
// either cannot be read, the command runs whole.
func narrowCmds(rule *config.RerunRule, g Result, idx []int, more map[int]CmdResult) []string {
	out := make([]string, len(idx))
	for k, i := range idx {
		c := g.Commands[i]
		out[k] = c.Cmd
		if rule == nil {
			continue
		}
		cases, ok := failedCases(c)
		if !ok {
			continue
		}
		if m, has := more[i]; has {
			mc, ok := failedCases(m)
			if !ok {
				continue
			}
			cases = append(cases, mc...)
		}
		if cmd, ok := NarrowCommand(rule, c.Cmd, cases); ok {
			out[k] = cmd
		}
	}
	return out
}

// restoreCmds gives the commands of a run of narrowed commands the gate commands they stand
// for, so results map back to the gate by command string too.
func restoreCmds(r Result, orig []string) Result {
	for k := range r.Commands {
		if k < len(orig) {
			r.Commands[k].Cmd = orig[k]
		}
	}
	return r
}

func triageCmdsAt(g Result, idx []int) []string {
	out := make([]string, len(idx))
	for k, i := range idx {
		out[k] = g.Commands[i].Cmd
	}
	return out
}
