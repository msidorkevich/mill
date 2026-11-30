package integrate

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
)

// Outcome is what Run found.
type Outcome struct {
	Result gate.Result // the first run
	// Rerun is the re-run of the first run's failing commands; zero when none ran.
	Rerun Rerun
}

// Rerun is the outcome of re-running a gate's failing commands once.
type Rerun struct {
	Passed    bool                // every failing command passed on the re-run
	Undecided string              // why the re-run cannot decide; such a re-run counts as failed
	Commands  []string            // the failing commands, as the gate ran them
	Tests     map[string][]string // the failing tests of each command whose output names them
}

// FlakyTests counts and lists what failed once: each named test, or the whole command when
// its output names none.
func (r Rerun) FlakyTests() (int, []string) {
	var names []string
	for _, cmd := range r.Commands {
		if t := r.Tests[cmd]; len(t) > 0 {
			names = append(names, t...)
		} else {
			names = append(names, cmd)
		}
	}
	return len(names), names
}

// Run runs req through gate.Check; the caller sets its slot, label, leftovers and notes. With
// rerun, a failure counts only when it repeats: when the gate ran and failed, its failing
// commands run once more in the same slot and worktree, after req.Then. A Go test command
// re-runs only its failing tests; a command whose failures cannot be parsed re-runs whole.
func Run(ctx context.Context, req gate.Request, rerun bool) (Outcome, error) {
	var out Outcome
	if rerun {
		then := req.Then
		req.Then = func(ctx context.Context, g gate.Result) error {
			if then != nil {
				if err := then(ctx, g); err != nil {
					return err
				}
			}
			if ctx.Err() != nil || CannotRun(g) != nil || g.Passed {
				return nil
			}
			var err error
			out.Rerun, err = rerunFailing(ctx, req, g)
			return err
		}
	}
	co, err := gate.Check(ctx, req)
	out.Result = co.Result
	return out, err
}

// rerunFailing runs each failing command of g once more, with req's options, leftovers and
// record but no slot of its own: it runs inside the slot of the first run.
func rerunFailing(ctx context.Context, req gate.Request, g gate.Result) (Rerun, error) {
	r := Rerun{Tests: map[string][]string{}}
	var cmds []string
	for _, cr := range g.Commands {
		if cr.Passed() {
			continue
		}
		r.Commands = append(r.Commands, cr.Cmd)
		tests, ok, err := gate.GoTestFailuresFromLog(cr.LogPath)
		if err != nil || !ok {
			cmds = append(cmds, cr.Cmd)
			continue
		}
		r.Tests[cr.Cmd] = tests
		cmds = append(cmds, goTestRerun(cr.Cmd, tests))
	}
	opts := req.Options
	opts.Cmds = cmds
	opts.LogDir = filepath.Join(opts.LogDir, "rerun")
	out, err := gate.Check(ctx, gate.Request{Options: opts, Now: req.Now, Leftovers: req.Leftovers, Record: req.Record})
	if err != nil {
		return r, err
	}
	rg := out.Result
	if ctx.Err() != nil {
		r.Undecided = "interrupted"
		return r, nil
	}
	if err := CannotRun(rg); err != nil {
		r.Undecided = err.Error()
		return r, nil
	}
	r.Passed = rg.Passed && len(rg.Commands) == len(cmds)
	return r, nil
}

// goTestRerun returns cmd narrowed to tests with -run when cmd is a plain `go test` command
// and every failure is a named test; otherwise cmd unchanged.
func goTestRerun(cmd string, tests []string) string {
	f := strings.Fields(cmd)
	if len(f) < 2 || f[0] != "go" || f[1] != "test" || strings.ContainsAny(cmd, ";&|<>`$()'\"\\\n") {
		return cmd
	}
	for _, a := range f[2:] {
		if a == "-run" || strings.HasPrefix(a, "-run=") || a == "--run" || strings.HasPrefix(a, "--run=") ||
			a == "-args" || a == "--args" {
			return cmd
		}
	}
	var top []string
	for _, t := range tests {
		if strings.HasPrefix(t, "pkg:") {
			return cmd // a package failed without a failing test: nothing narrower to run
		}
		name, _, _ := strings.Cut(t, "/")
		top = append(top, regexp.QuoteMeta(name))
	}
	if len(top) == 0 {
		return cmd
	}
	slices.Sort(top)
	top = slices.Compact(top)
	pattern := "^(" + strings.Join(top, "|") + ")$"
	return strings.Join(append([]string{"go", "test", "-run", shellQuote(pattern)}, f[2:]...), " ")
}

// shellQuote quotes s as one /bin/sh word.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// CannotRun reports why a gate result is not a verdict on the code: no commands, or a command
// that could not be started or was interrupted.
func CannotRun(g gate.Result) error {
	if len(g.Commands) == 0 {
		return errors.New(g.Reason)
	}
	for _, cr := range g.Commands {
		if strings.HasPrefix(cr.Error, "could not run") || cr.Error == "interrupted" {
			return fmt.Errorf("%s: %s", cr.Cmd, cr.Error)
		}
	}
	return nil
}
