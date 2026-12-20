package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// CIRerunEvent records that the keeper asked the status hook to re-run the failed jobs of the
// CI of a published head. Its seq is the ci-status event acted on; at most one is recorded per
// published commit.
const CIRerunEvent = "ci-rerun"

var (
	// The patterns of pipeline/testfiles.go for go test text output.
	rerunGoFail = regexp.MustCompile(`^\s*--- FAIL: (\S+) \(`)
	rerunGoPkg  = regexp.MustCompile(`^(?:FAIL|ok)\s*\t(\S+)`)
)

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
			_, err = k.ciRerun(ctx, ts.ID, rec, nil)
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
			SHA string `json:"sha"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return rec, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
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
// of queueing its CI fixer when every failing test the logs name is in a package the task's
// branch did not change. It reports whether it asked for the re-run (a failed hook is reported
// and counts as handled: the next pass tries again). A failure whose tests or packages cannot be
// named, one in a changed package, a head re-run already, or no status hook gives false.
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
	tests, ok, err := k.ciUnchangedTests(ctx, id, rec)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	return k.ciRerun(ctx, id, rec, tests)
}

// rerunEvent is the data of a ci-rerun event.
type rerunEvent struct {
	Seq    int64    `json:"seq"`
	SHA    string   `json:"sha"`
	Failed []string `json:"failed"`
}

// ciRerunOf returns the ci-rerun event of task id that names sha.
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
		if d.SHA == sha {
			return d, true, nil
		}
	}
	return rerunEvent{}, false, nil
}

// ciFailedTwice blocks the claimed task id, whose CI failed again at the head rr re-ran.
func (k *keeper) ciFailedTwice(ctx context.Context, id string, rec cistatus.Record, rr rerunEvent) error {
	var second []string
	for _, c := range cistatus.FailingChecks(rec) {
		if ts, _, named := rerunLogTests(c.Log); named {
			second = append(second, ts...)
		} else {
			second = append(second, c.Name)
		}
	}
	slices.Sort(second)
	reason := fmt.Sprintf("CI failed twice at %s: first run: %s; re-run: %s; fix them with mill review changes %s or re-run CI by hand",
		strx.Short(rec.SHA), strings.Join(rr.Failed, ", "), strings.Join(slices.Compact(second), ", "), id)
	return k.claims().Block(ctx, id, reason)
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
			SHA string `json:"sha"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA == sha {
			return true, nil
		}
	}
	return false, nil
}

// ciRerun sends the status hook the rerun event for the claimed task id and the CI failure rec,
// records the ci-rerun event when it succeeded and reports it. tests are the failing tests
// named; without them the failed check names are recorded. A hook that fails is logged and
// records nothing. It reports whether the hook was asked, successfully or not.
func (k *keeper) ciRerun(ctx context.Context, id string, rec cistatus.Record, tests []string) (bool, error) {
	if k.Cfg.Status == "" {
		return false, nil
	}
	if done, err := k.ciRerunDone(ctx, id, rec.SHA); err != nil || done {
		return false, err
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
		reason := fmt.Sprintf("exit %d: %s", res.ExitCode, res.Tail)
		if res.TimedOut {
			reason = fmt.Sprintf("timed out after %s: %s", k.Cfg.HookTimeout.Duration, res.Tail)
		}
		fail(reason)
		return true, nil
	}
	if _, err := k.Store.AppendEvent(ctx, CIRerunEvent, goalID, id, map[string]any{"seq": rec.Seq, "sha": rec.SHA, "failed": tests}); err != nil {
		return true, fmt.Errorf("record that the failed CI of %s at %s was re-run: %w", id, rec.SHA, err)
	}
	k.claims().Logf("%s: CI failed at %s in %s; re-running the failed jobs once", id, strx.Short(rec.SHA), strings.Join(tests, ", "))
	return true, nil
}

// ciUnchangedTests returns the failing tests the logs of the failed checks of rec name when
// every one is in a package directory in which the task's published change touches no file.
// ok is false when a failing check names no test, a test or its package cannot be told, a
// package lies outside the module, or a package was changed.
func (k *keeper) ciUnchangedTests(ctx context.Context, id string, rec cistatus.Record) (tests []string, ok bool, err error) {
	failing := cistatus.FailingChecks(rec)
	if len(failing) == 0 {
		return nil, false, nil
	}
	root := k.Paths.Root
	b, rerr := os.ReadFile(filepath.Join(root, "go.mod"))
	if rerr != nil {
		return nil, false, nil
	}
	module := rerunModule(string(b))
	if module == "" {
		return nil, false, nil
	}
	var pkgs []string
	for _, c := range failing {
		ts, ps, named := rerunLogTests(c.Log)
		if !named {
			return nil, false, nil
		}
		tests = append(tests, ts...)
		pkgs = append(pkgs, ps...)
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return nil, false, fmt.Errorf("load the branch of %s to see which packages it changed: %w", id, err)
	}
	if br.PublishedSHA == "" || br.PublishedSHA != rec.SHA {
		return nil, false, nil
	}
	// The published commit is the task's own change on its parent.
	files, cerr := gitx.ChangedPaths(ctx, root, rec.SHA+"^", rec.SHA)
	if cerr != nil {
		return nil, false, nil
	}
	changed := map[string]bool{}
	for _, f := range files {
		changed[path.Dir(f)] = true
	}
	for _, p := range pkgs {
		dir := "."
		if p != module {
			rel, in := strings.CutPrefix(p, module+"/")
			if !in {
				return nil, false, nil
			}
			dir = rel
		}
		if changed[dir] {
			return nil, false, nil
		}
	}
	slices.Sort(tests)
	return slices.Compact(tests), true, nil
}

// rerunLogTests returns the failing tests in go test text output and the import paths of the
// packages that hold them. named is false when the log names no failing test, a failing test
// has no package line, or a package fails without a failing test (a build error, a panic).
func rerunLogTests(log string) (tests, pkgs []string, named bool) {
	var pending []string
	for _, line := range strings.Split(log, "\n") {
		if m := rerunGoFail.FindStringSubmatch(line); m != nil {
			pending = append(pending, m[1])
			continue
		}
		m := rerunGoPkg.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		if strings.HasPrefix(line, "FAIL") {
			if len(pending) == 0 {
				return nil, nil, false
			}
			tests = append(tests, pending...)
			pkgs = append(pkgs, m[1])
		}
		pending = nil
	}
	if len(pending) > 0 || len(tests) == 0 {
		return nil, nil, false
	}
	return tests, pkgs, true
}

// rerunModule returns the module path declared in the go.mod contents mod.
func rerunModule(mod string) string {
	for _, line := range strings.Split(mod, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module"); ok && rest != "" && (rest[0] == ' ' || rest[0] == '\t') {
			return strings.Trim(strings.TrimSpace(rest), `"`)
		}
	}
	return ""
}
