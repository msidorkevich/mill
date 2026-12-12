package pipeline

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// triageResult says what a failed gate means after triage.
type triageResult struct {
	gate  gate.Result // the gate with re-run results folded in
	flaky []string    // commands that failed once and passed on the re-run
	// flakyTests, flakyRuns: see gate.TriageOutcome. flakySeq is the gate-flaky event that
	// records them, the first one when there are two.
	flakyTests map[string][]string
	flakyRuns  []gate.FlakyRun
	flakySeq   int64
	blocked    string           // non-empty: every remaining failure also fails on the start point
	findings   []prompt.Finding // when the gate still fails (recorded for `task show` when blocked)
	// realTests holds, per index into gate.Commands, the Go tests that failed in two of three
	// runs of a command whose first two runs failed on different tests. Only they are findings.
	realTests map[int][]string
	// envMissing is set when the gate environment could not run a program of a command:
	// blocked then says so, and there are no findings.
	envMissing *gate.EnvMissing
}

// EventGateEnvMissing is the event the pipeline's gate appends when a gate command could not
// run a program because the gate's environment does not have it on PATH. The task is
// blocked right after it, with no findings; a retry first re-runs the gate at the task's head.
const EventGateEnvMissing = "gate-env-missing"

// recordFlaky records and logs the commands that failed once and passed on a re-run, and
// returns the seq of the event.
func (p *Pipeline) recordFlaky(ctx context.Context, t store.Task, n int, flaky []string, flakyTests map[string][]string, runs []gate.FlakyRun) (int64, error) {
	data := map[string]any{"attempt": n, "commands": flaky}
	if len(runs) > 0 {
		data["runs"] = gate.FlakyEventRuns(runs)
	}
	if len(flakyTests) > 0 {
		data["tests"] = flakyTests
	}
	seq, err := p.Store.AppendEvent(ctx, "gate-flaky", "", t.ID, data)
	if err != nil {
		return 0, err
	}
	p.logf("%s a%d gate      flaky (passed on a re-run): %s", t.ID, n, strings.Join(flaky, "; "))
	for _, c := range flaky {
		if tests, ok := flakyTests[c]; ok {
			p.logf("%s a%d gate      flaky tests of `%s`: %s", t.ID, n, c, strings.Join(tests, ", "))
		}
	}
	return seq, nil
}

// triage turns what gate.Check's triage found into findings, events and the blocked reason:
// a command that also fails on the task's starting point is not the task's fault. The caller
// checks ctx first: an interrupted triage is meaningless.
func (p *Pipeline) triage(ctx context.Context, t store.Task, n int, startSHA string, to gate.TriageOutcome) (triageResult, error) {
	tr := triageResult{gate: to.Gate, flaky: to.Flaky, flakyTests: to.FlakyTests, flakyRuns: to.FlakyRuns, realTests: to.RealTests}
	if tr.gate.Passed {
		return tr, nil
	}
	if len(to.Failed) == 0 {
		tr.findings = gateFindings(tr.gate)
		return tr, nil
	}
	if em := to.EnvMissing; em != nil {
		return p.triageEnvMissing(ctx, t, n, tr, em)
	}
	if !p.Cfg.GateCheckBase {
		tr.findings = tr.gateFindings()
		return tr, nil
	}
	if to.BaseErr != nil || len(to.Base.Commands) != len(to.Failed) {
		err := to.BaseErr
		if err == nil {
			err = fmt.Errorf("ran %d of %d command(s) on the starting point", len(to.Base.Commands), len(to.Failed))
		}
		p.logf("%s a%d gate      warning: could not check the failing commands on the starting point %s, using the gate findings as they are: %v", t.ID, n, strx.ShortN(startSHA, 10), err)
		tr.findings = tr.gateFindings()
		return tr, nil
	}

	var causedHere, alsoOnBase []string
	for _, i := range to.Unstarted {
		// It never ran, so it is the attempt's failure: the starting point cannot explain it.
		causedHere = append(causedHere, tr.gate.Commands[i].Cmd)
		tr.findings = append(tr.findings, cmdFinding(tr.gate.Commands[i]))
	}
	tests := map[string]any{} // per command compared by failing tests: head, base, head_only
	for k, i := range to.Failed {
		c := tr.gate.Commands[i]
		b := to.Base.Commands[k]
		if b.Passed() {
			causedHere = append(causedHere, c.Cmd)
			f := cmdFinding(c)
			if real, restricted := tr.realTests[i]; restricted {
				f = realTestFinding(c, real)
			}
			f.Issue += fmt.Sprintf("\nIt passes on the task's starting point %s, so the task's changes cause it.", strx.ShortN(startSHA, 10))
			tr.findings = append(tr.findings, f)
			continue
		}
		cmp, ok := to.GoTests[i]
		if !ok {
			alsoOnBase = append(alsoOnBase, c.Cmd)
			continue
		}
		tests[c.Cmd] = map[string]any{"head": cmp.Head, "base": cmp.Base, "head_only": cmp.HeadOnly}
		if len(cmp.HeadOnly) == 0 {
			alsoOnBase = append(alsoOnBase, c.Cmd)
			continue
		}
		causedHere = append(causedHere, c.Cmd)
		tr.findings = append(tr.findings, goTestFinding(c, cmp, startSHA))
	}
	for _, c := range alsoOnBase {
		tr.findings = append(tr.findings, prompt.Finding{Source: "gate", Issue: fmt.Sprintf(
			"`%s` fails on the task's starting point %s too, so it is not caused by this task; do not try to fix it", c, strx.ShortN(startSHA, 10))})
	}
	if len(causedHere) == 0 {
		data := map[string]any{"attempt": n, "start": startSHA, "commands": alsoOnBase}
		if len(tests) > 0 {
			data["tests"] = tests
		}
		if _, err := p.Store.AppendEvent(ctx, "gate-base-failing", "", t.ID, data); err != nil {
			return tr, err
		}
		next := "mill task run --file <file> --retry"
		if t.GoalID != "" {
			next = fmt.Sprintf("mill run %s --retry-blocked", t.GoalID)
		}
		tr.blocked = fmt.Sprintf("gate command(s) %s fail on the task's starting point %s too, so this task did not cause them; fix it on %s, then %s",
			quoteCmds(alsoOnBase), strx.ShortN(startSHA, 10), p.Cfg.BaseBranch, next)
	} else if len(tests) > 0 {
		if _, err := p.Store.AppendEvent(ctx, "gate-base-compared", "", t.ID, map[string]any{"attempt": n, "start": startSHA, "tests": tests}); err != nil {
			return tr, err
		}
	}
	return tr, nil
}

// triageEnvMissing blocks the task on a gate command whose program is not on the gate's
// PATH: the environment, not the task, is at fault, so there is no finding and no
// gate-base-failing event, only an EventGateEnvMissing event the retry recognises.
func (p *Pipeline) triageEnvMissing(ctx context.Context, t store.Task, n int, tr triageResult, em *gate.EnvMissing) (triageResult, error) {
	tr.envMissing = em
	if _, err := p.Store.AppendEvent(ctx, "gate-env-missing", "", t.ID, map[string]any{
		"attempt": n, "command": em.Cmd, "program": em.Program, "path_head": em.PathHead,
	}); err != nil {
		return tr, err
	}
	next := "mill task run --file <file> --retry"
	if t.GoalID != "" {
		next = fmt.Sprintf("mill run %s --retry-blocked", t.GoalID)
	}
	tr.blocked = EnvMissingReason(em, next)
	return tr, nil
}

// EnvMissingReason is the blocked reason of a task whose gate could not run em's program;
// next is the command that retries the task.
func EnvMissingReason(em *gate.EnvMissing, next string) string {
	return fmt.Sprintf("the gate environment cannot run `%s`: `%s` is not on PATH (PATH seen by the gate: %s); fix the environment, then `%s`",
		em.Cmd, em.Program, strings.Join(em.PathHead, ":"), next)
}

// goTestExcerptLines caps the log excerpt in a finding about tests failing only on the head.
const goTestExcerptLines = 60

// goTestFinding describes a command whose head-only failing tests the task caused, with an
// excerpt of their output and the tests that fail on the starting point too.
func goTestFinding(c gate.CmdResult, cmp gate.GoTestComparison, startSHA string) prompt.Finding {
	issue := fmt.Sprintf("`%s` failed with these tests failing only on the task's head: %s. They pass on the task's starting point %s, so the task's changes cause them.",
		c.Cmd, strings.Join(cmp.HeadOnly, ", "), strx.ShortN(startSHA, 10))
	excerpt := testExcerpt(c, cmp.HeadOnly)
	if excerpt != "" {
		issue += " Output of those tests:\n" + indent(excerpt)
	} else if c.Tail != "" {
		issue += " Output (last lines):\n" + indent(c.Tail)
	}
	if pre := append(append([]string(nil), cmp.Shared...), cmp.BaseOnly...); len(pre) > 0 {
		slices.Sort(pre)
		issue += fmt.Sprintf("\nAlso failing on the starting point %s, not your fault; do not try to fix them: %s.", strx.ShortN(startSHA, 10), strings.Join(pre, ", "))
	}
	return prompt.Finding{Source: "gate", Issue: issue}
}

// testExcerpt returns the output of the named tests of a command's run: from its test
// reports when it wrote any, from the go test text in its log otherwise. It is empty when
// there is no such output; the caller then shows the command's Tail.
func testExcerpt(c gate.CmdResult, names []string) string {
	if c.Tests == nil {
		b, err := os.ReadFile(c.LogPath)
		if err != nil {
			return ""
		}
		return gate.GoTestExcerpt(string(b), names, goTestExcerptLines)
	}
	var lines []string
	for _, name := range names {
		out, _ := c.Tests.Output(name)
		if out = strings.TrimRight(out, "\n"); out != "" {
			lines = append(lines, strings.Split(out, "\n")...)
		}
	}
	if len(lines) > goTestExcerptLines {
		cut := len(lines) - (goTestExcerptLines - 1)
		lines = append(lines[:goTestExcerptLines-1], fmt.Sprintf("... (%d lines cut)", cut))
	}
	return strings.Join(lines, "\n")
}

// gateFindings is the findings of the triaged gate's failing commands; a command with real
// failing tests names only them.
func (tr triageResult) gateFindings() []prompt.Finding {
	if len(tr.gate.Commands) == 0 {
		return gateFindings(tr.gate)
	}
	var f []prompt.Finding
	for i, c := range tr.gate.Commands {
		if c.Passed() || c.Skipped {
			continue
		}
		if real, ok := tr.realTests[i]; ok {
			f = append(f, realTestFinding(c, real))
			continue
		}
		f = append(f, cmdFinding(c))
	}
	return f
}

// realTestFinding describes a command whose first two runs failed on different Go tests and
// whose third run failed some of them again: only those tests are the command's failures.
func realTestFinding(c gate.CmdResult, real []string) prompt.Finding {
	issue := fmt.Sprintf("`%s` failed with these tests failing in two of three runs: %s.", c.Cmd, strings.Join(real, ", "))
	excerpt := testExcerpt(c, real)
	if excerpt != "" {
		issue += " Output of those tests:\n" + indent(excerpt)
	} else if c.Tail != "" {
		issue += " Output (last lines):\n" + indent(c.Tail)
	}
	return prompt.Finding{Source: "gate", Issue: issue}
}

func quoteCmds(cmds []string) string {
	q := make([]string, len(cmds))
	for i, c := range cmds {
		q[i] = "`" + c + "`"
	}
	return strings.Join(q, ", ")
}
