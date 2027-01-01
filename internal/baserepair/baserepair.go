// Package baserepair decides what happens when the CI of the base branch is red: its failed CI
// is re-run once per head, and when a test fails in both runs, a goal that fixes it is drafted.
package baserepair

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Options is what Act works with.
type Options struct {
	Store  *store.Store
	Cfg    config.Config
	Root   string           // the repository root
	Out    io.Writer        // progress; nil discards it
	Stderr io.Writer        // failures; nil discards them
	Now    func() time.Time // the clock of the hook runner
}

// rerunFailureLogged holds the repository roots and base heads whose rerun hook failure was
// already logged, so that a failing hook is reported once per head, not at every pass.
var rerunFailureLogged sync.Map // headKey -> struct{}

type headKey struct{ root, head string }

// Act acts on b, the base CI state just read; pending says whether a check of that reading is
// still pending. The first red reading of a head asks the status hook to re-run the failed CI
// (base-rerun). The re-run has finished when a failing check has a URL that was not recorded
// then: Act drafts one goal for the tests that failed in both runs and records
// base-rerun-failed, after which the head is done. A failing hook is logged once per head and
// records nothing, so the next pass tries again. Without a status hook, for a base that is not
// red and while a check is pending, Act does nothing.
func Act(ctx context.Context, o Options, b store.BaseCI, pending bool) error {
	if o.Cfg.Status == "" || b.State != store.BaseCIRed || pending {
		return nil
	}
	first, asked, err := o.Store.BaseRerun(ctx, o.Root, b.HeadSHA)
	if err != nil {
		return err
	}
	if !asked {
		return rerun(ctx, o, b)
	}
	if _, done, err := o.Store.BaseRerunFailed(ctx, o.Root, b.HeadSHA); err != nil || done {
		return err
	}
	again := newChecks(first.Checks, b.Checks)
	if len(again) == 0 {
		return nil // b may still be the first failure
	}
	return failedAgain(ctx, o, b, first, again)
}

// rerun asks the status hook to re-run the failed CI of b and records the request.
func rerun(ctx context.Context, o Options, b store.BaseCI) error {
	r := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Root, Stderr: o.Stderr, Now: o.Now}
	if err := hook.BaseRerun(ctx, r, o.Cfg, o.Root, b.HeadSHA); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, dup := rerunFailureLogged.LoadOrStore(headKey{o.Root, b.HeadSHA}, struct{}{}); !dup {
			logf(o.Stderr, "%s: the failed CI was not re-run: %v; it is tried again in the next pass", at(b), err)
		}
		return nil
	}
	checks := b.Checks
	if checks == nil {
		checks = []store.BaseCICheck{}
	}
	// The CI is running again: an interrupt must not lose the record, or it is re-run twice.
	if _, err := o.Store.AppendEvent(context.WithoutCancel(ctx), "base-rerun", "", "", store.BaseRerunData{
		Root: o.Root, Branch: b.Branch, HeadSHA: b.HeadSHA, Checks: checks, RunURL: b.RunURL,
	}); err != nil {
		return fmt.Errorf("record that the failed CI of %s was re-run: %w; check that the mill database is writable, the next pass re-runs the CI again", at(b), err)
	}
	logf(o.Out, "%s: CI failed on %s; asked the status hook to re-run it", at(b), failing(checks))
	return nil
}

// failedAgain proposes the goal that fixes the tests that failed in the first run and in again,
// the failing checks of the re-run, and records the result.
func failedAgain(ctx context.Context, o Options, b store.BaseCI, first store.BaseRerunData, again []store.BaseCICheck) error {
	d := store.BaseRerunFailedData{Root: o.Root, Branch: b.Branch, HeadSHA: b.HeadSHA,
		Tests: inBoth(first.Checks, again), Goals: []string{}}
	var line string
	if len(d.Tests) == 0 {
		line = fmt.Sprintf("no fix goal drafted: no test is named as failing in both runs (first run: %s; re-run: %s)",
			failing(first.Checks), failing(again))
	} else {
		p, err := propose(ctx, o, b, again[0].URL, d.Tests)
		if err != nil {
			return err
		}
		d.Goals = append(d.Goals, p.Goals...)
		line = fmt.Sprintf("CI failed again on %s; %s", testNames(d.Tests), outcome(p))
	}
	if _, err := o.Store.AppendEvent(ctx, "base-rerun-failed", "", "", d); err != nil {
		return fmt.Errorf("record that the re-run CI of %s failed again: %w; check that the mill database is writable, the next pass records it", at(b), err)
	}
	logf(o.Out, "%s: %s", at(b), line)
	return nil
}

// propose proposes the goal that fixes tests, which failed in both CI runs of b. checkURL is the
// URL of a failing check of the re-run, used when b has no run URL.
func propose(ctx context.Context, o Options, b store.BaseCI, checkURL string, tests []store.BaseCITest) (flakyfix.Proposal, error) {
	url := b.RunURL
	if url == "" {
		url = checkURL
	}
	run := gate.FlakyRun{Cmd: "CI"}
	for _, t := range tests {
		if !slices.Contains(run.Tests, t.Name) {
			run.Tests = append(run.Tests, t.Name)
		}
		run.Failed = append(run.Failed, gate.TestCase{Package: t.Pkg, Name: t.Name})
	}
	p, err := flakyfix.Propose(ctx, o.Store, o.Cfg, flakyfix.Seen{
		Where: fmt.Sprintf("in the CI run %s at %s", url, strx.Short(b.HeadSHA)),
		Runs:  []gate.FlakyRun{run}, Dir: o.Root, Head: b.HeadSHA,
	})
	if err != nil {
		return flakyfix.Proposal{}, fmt.Errorf("propose a fix for %s, which failed twice in the CI of %s: %w; the next pass tries again, or plan the fix by hand with `mill plan`",
			testNames(tests), at(b), err)
	}
	return p, nil
}

// outcome says which goals of p fix the failure: drafted, reused or landed already.
func outcome(p flakyfix.Proposal) string {
	var parts []string
	if p.New != "" {
		s := fmt.Sprintf("drafted goal %s to fix it", p.New)
		if p.Approved {
			s += " (approved by mill)"
		} else {
			s += fmt.Sprintf("; approve it with `mill plan approve %s`", p.New)
		}
		parts = append(parts, s)
	}
	reused := slices.DeleteFunc(slices.Clone(p.Goals), func(id string) bool { return id == p.New })
	if len(reused) > 0 {
		parts = append(parts, "reused the open fix goal "+strings.Join(reused, ", "))
	}
	if len(p.Landed) > 0 {
		parts = append(parts, fmt.Sprintf("the fix of %s has landed, but this head lacks it", strings.Join(p.Landed, ", ")))
	}
	return strings.Join(parts, "; ")
}

// newChecks returns the checks of now with a URL that no check of first has: the forge gives a
// check that ran again a new URL.
func newChecks(first, now []store.BaseCICheck) []store.BaseCICheck {
	var out []store.BaseCICheck
	for _, c := range now {
		if c.URL != "" && !slices.ContainsFunc(first, func(f store.BaseCICheck) bool { return f.URL == c.URL }) {
			out = append(out, c)
		}
	}
	return out
}

// inBoth returns the tests (package and name) that checks of both runs name, in the order of
// again and without duplicates; it is never nil.
func inBoth(first, again []store.BaseCICheck) []store.BaseCITest {
	out := []store.BaseCITest{}
	for _, c := range again {
		for _, t := range c.Tests {
			if !slices.Contains(out, t) && slices.ContainsFunc(first, func(f store.BaseCICheck) bool { return slices.Contains(f.Tests, t) }) {
				out = append(out, t)
			}
		}
	}
	return out
}

// failing names what failed in checks: the tests of each check, or the check when it names none.
func failing(checks []store.BaseCICheck) string {
	var out []string
	for _, c := range checks {
		name := "check " + c.Name
		if len(c.Tests) > 0 {
			name = testNames(c.Tests)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	if len(out) == 0 {
		return "no named check"
	}
	return strings.Join(out, ", ")
}

func testNames(tests []store.BaseCITest) string {
	var out []string
	for _, t := range tests {
		if !slices.Contains(out, t.Name) {
			out = append(out, t.Name)
		}
	}
	return strings.Join(out, ", ")
}

// at names the base head of b in a line of text.
func at(b store.BaseCI) string {
	return fmt.Sprintf("base branch %s at %s", b.Branch, strx.Short(b.HeadSHA))
}

func logf(w io.Writer, format string, args ...any) {
	if w != nil {
		fmt.Fprintf(w, format+"\n", args...)
	}
}
