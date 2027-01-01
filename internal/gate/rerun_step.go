package gate

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// RerunStep is the step text of a re-run. commands holds, per command the re-run covers, the
// failed runs of it that say which tests are re-run. It counts the failing tests, or the
// commands when the tests of any command are not known.
func RerunStep(commands [][]CmdResult) string {
	tests, known := 0, true
	for _, runs := range commands {
		names, ok := grhTests(runs)
		if !ok {
			known = false
			break
		}
		tests += names
	}
	n, what := tests, "test"
	if !known {
		n, what = len(commands), "command"
	}
	if n != 1 {
		what += "s"
	}
	return fmt.Sprintf("re-run of %d failed %s", n, what)
}

// grhTests counts the failing tests of the runs of one command. ok is false when a run's
// failing tests cannot be read, none is found, or a package failed without a failing test.
func grhTests(runs []CmdResult) (n int, ok bool) {
	seen := map[string]bool{}
	for _, c := range runs {
		keys, ok, err := FailedTests(c)
		if err != nil || !ok {
			return 0, false
		}
		for _, k := range keys {
			if strings.HasPrefix(k, goPkgKey) {
				return 0, false
			}
			seen[k] = true
		}
	}
	return len(seen), len(seen) > 0
}

// AnnounceRerun runs the re-run run with o, labelled with step after the gate's label, and
// tells o.OnRerun about it: step before run starts and "" when it ended, with a context
// that is not cancelled. An error of the first call means run does not start. The errors of
// run and of the last call are both returned.
func AnnounceRerun(ctx context.Context, o Options, step string, run func(Options) error) (err error) {
	onRerun := o.OnRerun
	o.Label = label(o) + " " + step
	if onRerun != nil {
		if err := onRerun(ctx, step); err != nil {
			return err
		}
		defer func() {
			err = errors.Join(err, onRerun(context.WithoutCancel(ctx), ""))
		}()
	}
	return run(o)
}
