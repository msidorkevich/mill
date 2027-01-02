package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// CIRerunEvent records that the keeper asked the status hook to re-run the failed jobs of the
// CI of a published head. Its seq is the ci-status event acted on; at most one is recorded per
// published commit.
const CIRerunEvent = "ci-rerun"

// ciRerunAfterNothing re-runs the failed CI of every published task whose latest CI result is a
// failure of its published head that an older version's CI fixer found nothing to fix for
// (CIFixNothingEvent), unless the head was re-run already. It does nothing without a status
// hook.
func (k *keeper) ciRerunAfterNothing(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to re-run their failed CI: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		if slices.Contains(k.pollFailed, ts.ID) {
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
			if err := k.ciRerunPassed(ctx, ts.ID); err != nil {
				return err
			}
			rec, ok, err := k.ciRerunNothingDue(ctx, ts.ID)
			if err != nil || !ok {
				return err
			}
			_, err = k.ciRerun(ctx, ts.ID, rec, nil, store.CIRerunReasonFixNothing)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// ciRerunNothingDue returns the latest CI record of task id when it is a failure of the
// published head with a ci-fix-nothing event for that head and no ci-rerun event.
func (k *keeper) ciRerunNothingDue(ctx context.Context, id string) (cistatus.Record, bool, error) {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return cistatus.Record{}, false, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	rec, found, err := cistatus.Latest(ctx, k.Store, id)
	if err != nil || !found || rec.State != "failure" || br.PublishedSHA == "" || rec.SHA != br.PublishedSHA {
		return rec, false, err
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return rec, false, fmt.Errorf("read the events of %s to see whether its failed CI was re-run: %w", id, err)
	}
	nothing := false
	for _, e := range evs {
		if e.Kind != CIFixNothingEvent && e.Kind != CIRerunEvent {
			continue
		}
		var d struct {
			SHA    string `json:"sha"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return rec, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if e.Kind == CIRerunEvent && notFlakyRerun(d.Reason) {
			continue
		}
		if d.SHA != rec.SHA {
			continue
		}
		if e.Kind == CIRerunEvent {
			return rec, false, nil
		}
		nothing = true
	}
	return rec, nothing, nil
}

// ciRerunBeforeFix re-runs the failed jobs of the CI failure rec of the claimed task id instead
// of fixing it or sending it back when ciTriage finds every failing test unreachable from the
// change or known flaky. It reports whether it asked for the re-run (a failed hook is reported
// and counts as handled: the next pass tries again). A failure ciTriage cannot decide or sends
// back, a head re-run already, or no status hook gives false.
func (k *keeper) ciRerunBeforeFix(ctx context.Context, id string, rec cistatus.Record) (bool, error) {
	if k.Cfg.Status == "" {
		return false, nil
	}
	rr, found, err := k.ciRerunOf(ctx, id, rec.SHA)
	if err != nil {
		return false, err
	}
	if found {
		// A failure recorded after the re-run, at the same head: the re-run failed too.
		if rec.Seq <= rr.Seq {
			return false, nil
		}
		return true, k.ciFailedTwice(ctx, id, rec, rr)
	}
	tests, reason, ok, undecided, err := k.ciTriage(ctx, id, rec)
	if err != nil {
		return false, err
	}
	if !ok {
		if undecided != "" {
			k.claims().Logf("%s: CI triage cannot decide whether the failure at %s is caused by this change: %s; handing it to the CI fixer", id, strx.Short(rec.SHA), undecided)
		}
		return false, nil
	}
	return k.ciRerun(ctx, id, rec, tests, reason)
}

// rerunEvent is the data of a ci-rerun event.
type rerunEvent struct {
	Seq    int64    `json:"seq"`
	SHA    string   `json:"sha"`
	Failed []string `json:"failed"`
	Reason string   `json:"reason,omitempty"`
}

// notFlakyRerun reports whether a re-run with reason is of CI that was cancelled, not of a
// failure: of jobs that got no runner or of a cancelled run. Such a re-run is no flaky re-run.
func notFlakyRerun(reason string) bool {
	return reason == store.CIRerunReasonNoRunner || reason == store.CIRerunReasonCancelled
}

// ciRerunOf returns the ci-rerun event of task id that names sha. Re-runs of cancelled CI
// (notFlakyRerun) are ignored.
func (k *keeper) ciRerunOf(ctx context.Context, id, sha string) (rerunEvent, bool, error) {
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return rerunEvent{}, false, fmt.Errorf("read the events of %s to see whether its failed CI was re-run: %w", id, err)
	}
	for _, e := range evs {
		if e.Kind != CIRerunEvent {
			continue
		}
		var d rerunEvent
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return rerunEvent{}, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA == sha && !notFlakyRerun(d.Reason) {
			return d, true, nil
		}
	}
	return rerunEvent{}, false, nil
}

// ciFailedTwice acts on the claimed task id, whose CI failed again at the head rr re-ran. When
// ciTriage finds every test failing in the second run unreachable from the change or known
// flaky, it drafts the goal that fixes them (or reuses the open one) and holds the task on the
// flaky path (ciHoldFlaky), keeping its approval. Otherwise it blocks the task.
func (k *keeper) ciFailedTwice(ctx context.Context, id string, rec cistatus.Record, rr rerunEvent) error {
	tests, _, ok, _, err := k.ciTriage(ctx, id, rec)
	if err != nil {
		return err
	}
	if ok {
		held, err := k.ciHoldFlaky(ctx, id, rec, tests)
		if err != nil || held {
			return err
		}
	}
	var second []string
	for _, c := range cistatus.FailingChecks(rec) {
		if ts, named := cistatus.FailingTests(c.Log); named {
			for _, t := range ts {
				second = append(second, t.Name)
			}
		} else {
			second = append(second, c.Name)
		}
	}
	slices.Sort(second)
	reason := fmt.Sprintf("CI failed twice at %s: first run: %s; re-run: %s; it clears by itself once CI at %s passes (re-run it), or send it back with mill review changes %s",
		strx.Short(rec.SHA), strings.Join(rr.Failed, ", "), strings.Join(slices.Compact(second), ", "), strx.Short(rec.SHA), id)
	return k.claims().BlockWithClear(ctx, id, reason, store.BlockClear{Kind: store.ClearCIGreen, Ref: rec.SHA})
}

// ciHoldFlaky proposes the goal that fixes tests, which failed again in the re-run of the CI
// failure rec of the claimed task id, and holds the task (store.HoldFlaky) in phase ci at the
// published head until it lands. It reports false, holding nothing, when no open goal fixes
// them (every fix has landed): the task is blocked then.
func (k *keeper) ciHoldFlaky(ctx context.Context, id string, rec cistatus.Record, tests []string) (bool, error) {
	p, err := flakyfix.Propose(ctx, k.Store, k.Cfg, flakyfix.Seen{TaskID: id, Where: "the CI run of " + strx.Short(rec.SHA), EventSeq: rec.Seq,
		Runs: []gate.FlakyRun{{Cmd: "CI", Tests: tests}}, Dir: k.Paths.Root, Head: rec.SHA})
	if err != nil {
		return false, fmt.Errorf("propose a fix for the CI tests of %s that failed again (%s): %w", id, strings.Join(tests, ", "), err)
	}
	if p.New != "" {
		k.claims().Logf("%s: drafted goal %s to fix the flaky tests", id, p.New)
	}
	if len(p.Goals) == 0 {
		k.claims().Logf("%s: no open goal fixes %s, which failed again at %s; the task is blocked", id, strings.Join(tests, ", "), strx.Short(rec.SHA))
		return false, nil
	}
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load %s to hold it for its flaky CI: %w", id, err)
	}
	goals := strings.Join(p.Goals, ", ")
	reason := fmt.Sprintf("CI failed again at %s on %s, which %s's change cannot reach: the failure is not caused by this task; held until fix goal %s lands (mill goal show %s)",
		strx.Short(rec.SHA), strings.Join(tests, ", "), id, goals, p.Goals[0])
	fe := &publish.FlakyGateError{TaskID: id, Phase: "ci", Head: rec.SHA, Commands: []string{"CI"},
		Tests: map[string][]string{"CI": tests}, Goals: p.Goals, Landed: p.Landed, Reason: reason}
	return true, k.claims().Hold(ctx, t, fe)
}

// ciRerunPassed acts on the claimed published task id when the latest CI result is a success
// at the published head that a ci-rerun event for it precedes: it records ci-flaky with the
// tests that failed in the first run and drafts a flaky-fix goal for them, once per head.
func (k *keeper) ciRerunPassed(ctx context.Context, id string) error {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	rec, found, err := cistatus.Latest(ctx, k.Store, id)
	if err != nil || !found || rec.State != "success" || br.PublishedSHA == "" || rec.SHA != br.PublishedSHA {
		return err
	}
	rr, found, err := k.ciRerunOf(ctx, id, rec.SHA)
	if err != nil || !found || rec.Seq <= rr.Seq {
		return err
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return fmt.Errorf("read the events of %s to see whether its flaky CI was recorded: %w", id, err)
	}
	for _, e := range evs {
		if e.Kind != "ci-flaky" {
			continue
		}
		var d store.CIFlakyData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA == rec.SHA {
			return nil
		}
	}
	goalID, _ := store.SplitTaskID(id)
	tests := rr.Failed
	if tests == nil {
		tests = []string{}
	}
	seq, err := k.Store.AppendEvent(ctx, "ci-flaky", goalID, id, store.CIFlakyData{SHA: rec.SHA, Tests: tests})
	if err != nil {
		return fmt.Errorf("record that the CI of %s at %s passed on the re-run: %w", id, rec.SHA, err)
	}
	k.claims().Logf("%s: CI passed on the re-run at %s; %s recorded as flaky", id, strx.Short(rec.SHA), strings.Join(tests, ", "))
	p, err := flakyfix.Propose(ctx, k.Store, k.Cfg, flakyfix.Seen{TaskID: id, Where: "the CI run of " + strx.Short(rec.SHA), EventSeq: seq,
		Runs: []gate.FlakyRun{{Cmd: "CI", Tests: tests}}, Dir: k.Paths.Root, Head: rec.SHA})
	if err != nil {
		return fmt.Errorf("propose a fix for the flaky CI tests of %s (%s): %w", id, strings.Join(tests, ", "), err)
	}
	if p.New != "" {
		k.claims().Logf("%s: drafted goal %s to fix the flaky tests", id, p.New)
	}
	return nil
}

// ciRerunDone reports whether a ci-rerun event names sha.
func (k *keeper) ciRerunDone(ctx context.Context, id, sha string) (bool, error) {
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to see whether its failed CI was re-run: %w", id, err)
	}
	for _, e := range evs {
		if e.Kind != CIRerunEvent {
			continue
		}
		var d struct {
			SHA    string `json:"sha"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA == sha && !notFlakyRerun(d.Reason) {
			return true, nil
		}
	}
	return false, nil
}

// ciRerun sends the status hook the rerun event for the claimed task id and the CI failure rec,
// records the ci-rerun event when it succeeded and reports it. tests are the failing tests
// named; without them the failed check names are recorded. reason is the store.CIRerunReason
// constant the event records and picks the log line. A hook that fails is logged and
// records nothing. It reports whether the hook was asked, successfully or not.
func (k *keeper) ciRerun(ctx context.Context, id string, rec cistatus.Record, tests []string, reason string) (bool, error) {
	if k.Cfg.Status == "" {
		return false, nil
	}
	if !notFlakyRerun(reason) {
		if done, err := k.ciRerunDone(ctx, id, rec.SHA); err != nil || done {
			return false, err
		}
	}
	if len(tests) == 0 {
		for _, c := range cistatus.FailingChecks(rec) {
			tests = append(tests, c.Name)
		}
	}
	if tests == nil {
		tests = []string{}
	}
	if err := k.claims().Activity(ctx, id, "re-run the failed CI"); err != nil {
		return false, err
	}
	fail := func(reason string) {
		k.claims().Logf("%s: the failed CI of %s was not re-run: %s; it is tried again in the next pass", id, strx.Short(rec.SHA), reason)
	}
	goalID, _ := store.SplitTaskID(id)
	doc, err := hook.Build(ctx, k.Store, k.Cfg, k.Paths.Root, id, hook.EventRerun, "")
	if err != nil {
		fail(err.Error())
		return true, nil
	}
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Stderr: k.Stderr, Now: k.Now}
	res, err := r.Run(ctx, hook.EventRerun, goalID, id, doc)
	switch {
	case err != nil:
		fail(err.Error())
		return true, nil
	case res.Skipped:
		fail("the status hook is not configured; set `status` in .mill/config.toml")
		return true, nil
	case res.Failed():
		why := fmt.Sprintf("exit %d: %s", res.ExitCode, res.Tail)
		if res.TimedOut {
			why = fmt.Sprintf("timed out after %s: %s", k.Cfg.HookTimeout.Duration, res.Tail)
		}
		fail(why)
		return true, nil
	}
	if _, err := k.Store.AppendEvent(ctx, CIRerunEvent, goalID, id, store.CIRerunData{Seq: rec.Seq, SHA: rec.SHA, Failed: tests, Reason: reason}); err != nil {
		return true, fmt.Errorf("record that the failed CI of %s at %s was re-run: %w", id, rec.SHA, err)
	}
	switch reason {
	case store.CIRerunReasonNoRunner:
		k.claims().Logf("%s: CI jobs %s were cancelled before getting a runner at %s: re-running CI", id, strings.Join(tests, ", "), strx.Short(rec.SHA))
	case store.CIRerunReasonCancelled:
		k.claims().Logf("%s: CI run %s was cancelled at %s: re-running CI", id, strings.Join(tests, ", "), strx.Short(rec.SHA))
	case store.CIRerunReasonUnreachable:
		k.claims().Logf("%s: CI red on %s, not reachable from this change: re-running CI", id, strings.Join(tests, ", "))
	case store.CIRerunReasonKnownFlaky:
		k.claims().Logf("%s: CI red on %s, known flaky: re-running CI", id, strings.Join(tests, ", "))
	default:
		k.claims().Logf("%s: CI failed at %s in %s; re-running the failed jobs once", id, strx.Short(rec.SHA), strings.Join(tests, ", "))
	}
	return true, nil
}

// ciTriage decides whether the CI failure rec of task id is re-run instead of sent back. It
// names the failing tests of every failed check of rec and computes what the published change
// rec.SHA reaches from its parent (reach.Reach). It returns the failing test names and the
// reason of the re-run: store.CIRerunReasonUnreachable when no failing test is in a package the
// change reaches (a docs-only change reaches none), store.CIRerunReasonKnownFlaky when every
// reachable one is known flaky (store.KnownFlakyTests). ok is false when the failure is sent
// back: a check names no test, the reach cannot be computed, or a reachable failing test is not
// known flaky. Without a ci_reach_cmd for a code change every failing test counts as reachable.
// undecided is non-empty exactly when ok is false without a decided send-back: it names why
// triage could not decide.
func (k *keeper) ciTriage(ctx context.Context, id string, rec cistatus.Record) (tests []string, reason string, ok bool, undecided string, err error) {
	failing := cistatus.FailingChecks(rec)
	if len(failing) == 0 {
		return nil, "", false, "no failing check in the CI result", nil
	}
	var failed []cistatus.FailedTest
	for _, c := range failing {
		if c.Log == "" {
			return nil, "", false, fmt.Sprintf("check %s has no log", c.Name), nil
		}
		ts, named := cistatus.FailingTests(c.Log)
		if !named {
			return nil, "", false, fmt.Sprintf("the log of check %s names no failing test (or a failing package with no named test)", c.Name), nil
		}
		failed = append(failed, ts...)
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return nil, "", false, "", fmt.Errorf("load the branch of %s to see what its change reaches: %w", id, err)
	}
	if br.PublishedSHA == "" || br.PublishedSHA != rec.SHA {
		published := "none"
		if br.PublishedSHA != "" {
			published = strx.Short(br.PublishedSHA)
		}
		return nil, "", false, fmt.Sprintf("the branch is not at the published head (published %s vs CI head %s)", published, strx.Short(rec.SHA)), nil
	}
	// The published commit is the task's own change on its parent.
	res, rerr := reach.Reach(ctx, &k.Cfg, k.Paths.Root, rec.SHA+"^", rec.SHA)
	if rerr != nil {
		return nil, "", false, fmt.Sprintf("the reach of the change at %s cannot be computed (%v)", strx.Short(rec.SHA), rerr), nil
	}
	var reachable []string
	for _, t := range failed {
		tests = append(tests, t.Name)
		if res.Unknown || res.Reaches(t.Pkg) {
			reachable = append(reachable, t.Name)
		}
	}
	slices.Sort(tests)
	tests = slices.Compact(tests)
	if len(reachable) == 0 {
		return tests, store.CIRerunReasonUnreachable, true, "", nil
	}
	known, err := k.Store.KnownFlakyTests(ctx, reachable)
	if err != nil {
		return nil, "", false, "", err
	}
	for _, t := range reachable {
		if !slices.Contains(known, t) {
			return nil, "", false, "", nil
		}
	}
	return tests, store.CIRerunReasonKnownFlaky, true, "", nil
}
