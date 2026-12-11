package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

// flakyGate is a gate that passes only because its failures passed on a re-run.
type flakyGate struct {
	n        int    // the attempt
	dir      string // the task's worktree
	startSHA string
	gate     gateRun
}

// flakyDecision says what a flaky gate means for the task. Without a reason and findings the
// gate passes.
type flakyDecision struct {
	reason   string           // non-empty: the task is blocked with it
	findings []prompt.Finding // non-empty: a normal gate failure
	sig      signature        // of that failure
}

// FlakyBlockPending reports whether a flaky gate was the last thing to happen to the task: no
// attempt of it left a sign since its latest gate-flaky-blocked event. Its next run starts
// by re-running the gate at its head. Moving the task onto its base in between is no attempt,
// nor is the gate or the verifier that checks a resolved conflict of the move.
func FlakyBlockPending(ctx context.Context, s *store.Store, taskID string) (bool, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to find whether a flaky gate blocked it: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		switch evs[i].Kind {
		case "gate-flaky-blocked":
			return true, nil
		case "attempt-findings", "owns-outside", StackedEvent:
			return false, nil
		case "task-gate":
			// publish numbers its gates with the latest attempt, but marks their phase.
			var d struct {
				Attempt *int `json:"attempt"`
				Publish bool `json:"publish"`
				Rebase  bool `json:"rebase"`
				Keeper  bool `json:"keeper"`
				Sync    bool `json:"sync"`
			}
			if err := json.Unmarshal(evs[i].Data, &d); err != nil {
				return false, fmt.Errorf("task %s: corrupt gate event %d: %w; check the mill database", taskID, evs[i].Seq, err)
			}
			if d.Attempt != nil && !d.Publish && !d.Rebase && !d.Keeper && !d.Sync {
				return false, nil
			}
		}
	}
	return false, nil
}

// flakyItem is one flaky test or unnamed flaky command, with the run it failed in.
type flakyItem struct {
	store.FlakyName
	run gate.FlakyRun
}

// flakyItems lists what is flaky in runs, as flakyfix.Propose names it: tests without their
// subtest part, and the commands whose tests are not known.
func flakyItems(runs []gate.FlakyRun) []flakyItem {
	var out []flakyItem
	add := func(kind, name string, r gate.FlakyRun) {
		n := store.FlakyName{Kind: kind, Name: name}
		if !slices.ContainsFunc(out, func(it flakyItem) bool { return it.FlakyName == n }) {
			out = append(out, flakyItem{n, r})
		}
	}
	for _, r := range runs {
		named := false
		for _, t := range r.Tests {
			if strings.HasPrefix(t, "pkg:") {
				continue // a package that failed without a failing test (see gate.FailedTests)
			}
			named = true
			add(store.FlakyTest, flakyTopTest(t), r)
		}
		if !named {
			add(store.FlakyCommand, r.Cmd, r)
		}
	}
	return out
}

// flakyTopTest returns a test's name without its subtest part.
func flakyTopTest(name string) string {
	if top, _, _ := strings.Cut(name, "/"); top != "" {
		return top
	}
	return name
}

// decideFlaky decides what a flaky gate of t means: it passes (a keeper fixer's run, or a fix
// goal's task and somebody else's flake), it fails like any gate (the task added the flaky
// test, or is to fix it), or it blocks the task until the flaky test is fixed, for which a
// goal is proposed. The caller checks ctx afterwards: an interrupted decision is meaningless.
func (p *Pipeline) decideFlaky(ctx context.Context, t store.Task, fg flakyGate) (flakyDecision, error) {
	tr := fg.gate.triage
	items := flakyItems(tr.flakyRuns)
	if origin, _ := attemptOrigin(ctx); origin != store.OriginRun {
		if prop, err := p.proposeFlakyFix(ctx, t, fg); err != nil {
			p.logf("%s a%d gate      no goal was created to fix the flaky test: %v; plan the fix by hand with `mill plan`", t.ID, fg.n, err)
		} else if prop.New != "" {
			p.logf("%s a%d gate      created goal %s (draft): %s; approve it with `mill plan approve %s`", t.ID, fg.n, prop.New, prop.Title, prop.New)
		}
		return flakyDecision{}, nil
	}
	if t.GoalID != "" {
		fixes, err := p.Store.FlakyFixes(ctx, t.GoalID)
		if err != nil {
			return flakyDecision{}, err
		}
		if len(fixes) > 0 {
			var mine []flakyItem
			for _, it := range items {
				if slices.Contains(fixes, it.FlakyName) {
					mine = append(mine, it)
				}
			}
			return p.flakyFailure(fg, mine, "this task is to fix it"), nil
		}
	}
	var own []flakyItem
	for _, it := range items {
		if it.Kind == store.FlakyTest && p.flakyOwnTest(ctx, t, fg, it.Name) {
			own = append(own, it)
		}
	}
	if len(own) > 0 {
		return p.flakyFailure(fg, own, "this task added it"), nil
	}
	if ctx.Err() != nil {
		return flakyDecision{}, nil
	}
	return p.blockFlaky(ctx, t, fg, items)
}

// blockFlaky proposes the goal that fixes items and records that they block the task.
func (p *Pipeline) blockFlaky(ctx context.Context, t store.Task, fg flakyGate, items []flakyItem) (flakyDecision, error) {
	prop, err := p.proposeFlakyFix(ctx, t, fg)
	if ctx.Err() != nil {
		return flakyDecision{}, nil
	}
	reason := flakyLabel(items)
	if err != nil {
		p.logf("%s a%d gate      proposing a fix of the flaky test failed: %v", t.ID, fg.n, err)
		reason += ": mill could not propose its fix; plan it by hand, merge it, then retry this task"
	} else {
		reason += fmt.Sprintf(": its fix is proposed as %s; merge it, then retry this task", strings.Join(prop.Goals, ", "))
	}
	tr := fg.gate.triage
	data := store.GateFlakyBlockedData{Attempt: fg.n, Commands: tr.flaky, Tests: tr.flakyTests, Goals: prop.Goals}
	if data.Tests == nil {
		data.Tests = map[string][]string{}
	}
	if data.Goals == nil {
		data.Goals = []string{}
	}
	if _, err := p.Store.AppendEvent(context.WithoutCancel(ctx), "gate-flaky-blocked", "", t.ID, data); err != nil {
		return flakyDecision{}, fmt.Errorf("record that a flaky gate blocks attempt %d: %w", fg.n, err)
	}
	p.logf("%s a%d gate      BLOCKED by %s (%s)", t.ID, fg.n, flakyLabel(items), p.since(fg.gate.started))
	return flakyDecision{reason: reason}, nil
}

// proposeFlakyFix proposes the goals that fix what is flaky in fg.
func (p *Pipeline) proposeFlakyFix(ctx context.Context, t store.Task, fg flakyGate) (flakyfix.Proposal, error) {
	tr := fg.gate.triage
	prop, err := flakyfix.Propose(ctx, p.Store, p.Cfg, flakyfix.Seen{
		TaskID: t.ID, Where: fmt.Sprintf("attempt %d", fg.n), EventSeq: tr.flakySeq, Runs: tr.flakyRuns,
	})
	if err == nil && len(prop.Goals) == 0 {
		err = errors.New("the flaky runs name nothing to fix")
	}
	return prop, err
}

// flakyLabel names items in a block reason.
func flakyLabel(items []flakyItem) string {
	s := "flaky test " + items[0].Name
	if items[0].Kind == store.FlakyCommand {
		s = "flaky `" + oneLine(items[0].Name) + "`"
	}
	if len(items) > 1 {
		s += fmt.Sprintf(" and %d more", len(items)-1)
	}
	return s
}

// flakyIdentifier matches an identifier in a test's name.
var flakyIdentifier = regexp.MustCompile(`[\p{L}_$][\p{L}\p{N}_$]*`)

// flakyOwnTest reports whether the task itself added the test name: it does not occur in the
// repository at the task's starting point. When that cannot be decided, the test is not the
// task's own.
func (p *Pipeline) flakyOwnTest(ctx context.Context, t store.Task, fg flakyGate, name string) bool {
	unknown := func(why any) bool {
		p.logf("%s a%d gate      cannot tell whether this task added the flaky test %s, assuming it did not: %v", t.ID, fg.n, name, why)
		return false
	}
	// A JUnit name may carry a signature or an index: "adds(int)[1]".
	base := name
	if i := strings.IndexAny(base, "(["); i >= 0 {
		base = base[:i]
	}
	ids := flakyIdentifier.FindAllString(base, -1)
	if len(ids) == 0 {
		return unknown("its name holds no identifier")
	}
	if fg.startSHA == "" {
		return unknown("the task has no recorded starting point")
	}
	found, err := gitx.GrepTree(ctx, fg.dir, fg.startSHA, ids[len(ids)-1])
	if err != nil {
		return unknown(err)
	}
	return !found
}

// flakyFailure is the gate failure of attempt fg.n for items, each with a finding saying why
// it counts against the task; it is no failure without items.
func (p *Pipeline) flakyFailure(fg flakyGate, items []flakyItem, why string) flakyDecision {
	var d flakyDecision
	names := []string{}
	for _, it := range items {
		names = append(names, it.Name)
		d.findings = append(d.findings, flakyFinding(fg.gate.gate, it, why))
	}
	slices.Sort(names)
	d.sig = signature{Attempt: fg.n, Kind: signatureGate, Tests: slices.Compact(names), Files: []string{}}
	return d
}

// flakyFinding describes a flaky test or command the task is to fix, with the output of its
// first run; g is the gate before its re-runs.
func flakyFinding(g gate.Result, it flakyItem, why string) prompt.Finding {
	what := "the test " + it.Name
	if it.Kind == store.FlakyCommand {
		what = "`" + it.Name + "`"
	}
	issue := fmt.Sprintf("%s is flaky: it failed and then passed on the same code, and %s. Find the cause and fix it; do not skip or retry it.", what, why)
	if it.Kind == store.FlakyTest {
		c := gate.CmdResult{Cmd: it.run.Cmd, LogPath: it.run.LogPath}
		for _, gc := range g.Commands {
			if gc.Cmd == c.Cmd && gc.LogPath == c.LogPath {
				c = gc // with its test reports
			}
		}
		var names []string
		for _, n := range it.run.Tests {
			if flakyTopTest(n) == it.Name {
				names = append(names, n)
			}
		}
		if out := testExcerpt(c, names); out != "" {
			return prompt.Finding{Source: "gate", Issue: issue + " Output of the failed run:\n" + indent(out)}
		}
	}
	if tail := gate.FlakyEventRuns([]gate.FlakyRun{it.run})[0].Tail; tail != "" {
		issue += " Output of the failed run (last lines):\n" + indent(tail)
	}
	return prompt.Finding{Source: "gate", Issue: issue}
}
