// Package cistatus decides when to ask the status hook about a published task, runs it and
// records what changed as ci-status events. It knows nothing about any forge: everything it
// learns comes from the hook's mill/status@1 document.
package cistatus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Event is the event kind recorded when a task's CI state or published head changes.
const Event = "ci-status"

const publishedEvent = "task-published"

// Record is one ci-status event. LastQuery is when the status hook last ran for the task
// (successfully or not): the newer of At and the task's latest status hook-run event.
type Record struct {
	Seq    int64              `json:"seq"`
	At     time.Time          `json:"at"`
	SHA    string             `json:"sha"`
	State  string             `json:"state"`
	URL    string             `json:"url,omitempty"`
	Checks []hook.StatusCheck `json:"checks"`
	// Draft is the forge's draft flag; nil when unknown. Mergeable is the forge's
	// mergeability: "mergeable", "conflicting" or "unknown" (also when not recorded).
	Draft     *bool     `json:"draft,omitempty"`
	Mergeable string    `json:"mergeable"`
	LastQuery time.Time `json:"-"`
	// checksUnread is set when the event's checks are missing or cannot be read; Checks is
	// then nil and the record never equals a reported status (see unchanged).
	checksUnread bool
}

// Change is a ci-status event Poll appended. Previous is the state recorded before it ("" when
// there was none).
type Change struct {
	TaskID   string             `json:"task_id"`
	SHA      string             `json:"sha"`
	State    string             `json:"state"`
	URL      string             `json:"url,omitempty"`
	Checks   []hook.StatusCheck `json:"checks"`
	Previous string             `json:"previous"`
}

// Options configure Poll.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	Root  string // the repository root the hook runs in
	Goal  string // when set, only tasks of this goal are polled
	// Out gets one line per change; Stderr gets hook failures.
	Out, Stderr io.Writer
	// Now is the clock. Defaults to time.Now. Event times come from the store's clock, so
	// tests give both the same clock.
	Now func() time.Time
}

// Latest reads the newest ci-status event of taskID. The bool is false when there is none;
// LastQuery is set from the task's latest status hook-run either way.
func Latest(ctx context.Context, s *store.Store, taskID string) (Record, bool, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return Record{}, false, fmt.Errorf("read the events of %s for its CI status: %w", taskID, err)
	}
	return latest(evs, taskID)
}

func latest(evs []store.Event, taskID string) (Record, bool, error) {
	var rec Record
	var found, ran bool
	var ranAt time.Time
	for i := len(evs) - 1; i >= 0 && !(found && ran); i-- {
		e := evs[i]
		switch {
		case e.Kind == Event && !found:
			var err error
			if rec, err = decode(e, taskID); err != nil {
				return Record{}, false, err
			}
			found = true
		case e.Kind == hook.RunEvent && !ran:
			var d struct {
				Event string `json:"event"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return Record{}, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", hook.RunEvent, e.Seq, taskID, err)
			}
			if d.Event == hook.EventStatus {
				ranAt, ran = e.At, true
			}
		}
	}
	rec.LastQuery = rec.At
	if ran && ranAt.After(rec.LastQuery) {
		rec.LastQuery = ranAt
	}
	return rec, found, nil
}

// decode reads ci-status event e of taskID. It leaves LastQuery unset. Checks that are missing
// or cannot be read leave Checks nil and mark the record's checks unread, so the next status
// is recorded again.
func decode(e store.Event, taskID string) (Record, error) {
	var d struct {
		SHA       string          `json:"sha"`
		State     string          `json:"state"`
		URL       string          `json:"url"`
		Checks    json.RawMessage `json:"checks"`
		Draft     *bool           `json:"draft"`
		Mergeable string          `json:"mergeable"`
	}
	if err := json.Unmarshal(e.Data, &d); err != nil {
		return Record{}, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", Event, e.Seq, taskID, err)
	}
	if d.Mergeable == "" {
		d.Mergeable = hook.MergeableUnknown
	}
	rec := Record{Seq: e.Seq, At: e.At, SHA: d.SHA, State: d.State, URL: d.URL,
		Draft: d.Draft, Mergeable: d.Mergeable}
	if len(d.Checks) == 0 || string(d.Checks) == "null" || json.Unmarshal(d.Checks, &rec.Checks) != nil {
		rec.Checks, rec.checksUnread = nil, true
	}
	return rec, nil
}

// Due reports whether the status hook should run for a task whose published head is
// publishedSHA: nothing is recorded, the record is of another head, its state is not final
// (success or failure), or the last query is older than interval.
func Due(rec Record, found bool, publishedSHA string, now time.Time, interval time.Duration) bool {
	if !found || rec.SHA != publishedSHA || !final(rec.State) {
		return true
	}
	last := rec.LastQuery
	if rec.At.After(last) {
		last = rec.At
	}
	return now.Sub(last) >= interval
}

func final(state string) bool { return state == "success" || state == "failure" }

// Display is the CI column for a task: "-" when nothing is recorded, the state when the
// record is of the published head, otherwise "stale (<sha8>)".
func Display(rec Record, found bool, publishedSHA string) string {
	switch {
	case !found:
		return "-"
	case rec.SHA == publishedSHA:
		return rec.State
	}
	return fmt.Sprintf("stale (%s)", strx.Short(rec.SHA))
}

// FailingChecks returns the checks of rec whose state is failure.
func FailingChecks(rec Record) []hook.StatusCheck {
	var out []hook.StatusCheck
	for _, c := range rec.Checks {
		if c.State == "failure" {
			out = append(out, c)
		}
	}
	return out
}

// Poll runs the status hook for every due published task (of o.Goal when set), in publish
// order, then for the blocked tasks waiting for green CI at their published head on the same
// rule; a blocked task's result is recorded but never sets its status. It records each changed
// status (see unchanged) as a ci-status event, printing one line per
// change to o.Out. A recorded final result of the published head also makes the task ci-green or
// ci-red. A failing hook is reported on o.Stderr and recorded by the hook runner;
// it changes nothing and Poll goes on with the next task. It also goes on after a task it
// cannot query or record: the changes are returned with the joined *TaskErrors (see
// ReportFailures). A cancelled ctx ends it at once. With no status hook configured Poll does
// nothing.
func Poll(ctx context.Context, o Options) ([]Change, error) {
	if o.Cfg.Status == "" {
		return nil, nil
	}
	now := o.Now
	if now == nil {
		now = time.Now
	}
	out, stderr := o.Out, o.Stderr
	if out == nil {
		out = io.Discard
	}
	ids, errs, err := publishedTasks(ctx, o.Store, o.Goal)
	if err != nil {
		return nil, err
	}
	blocked, err := blockedTasks(ctx, o.Store, o.Root, o.Goal, ids)
	if err != nil {
		return nil, err
	}
	runner := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Root, Stderr: stderr, Now: now}
	var changes []Change
	for _, id := range append(ids[:len(ids):len(ids)], blocked...) {
		c, err := pollTask(ctx, o, runner, id, now, slices.Contains(blocked, id))
		if c != nil {
			changes = append(changes, *c)
			fmt.Fprintln(out, line(*c))
		}
		if err != nil {
			errs = append(errs, &TaskError{TaskID: id, Err: err})
			if ctx.Err() != nil {
				break
			}
		}
	}
	return changes, errors.Join(errs...)
}

// pollTask runs the status hook for published task id when it is due and records its changed
// state or head, which it returns; nil when there is none. It returns the recorded change
// together with the error when only setting the task's status failed.
func pollTask(ctx context.Context, o Options, runner hook.Runner, id string, now func() time.Time, blocked bool) (*Change, error) {
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	if blocked && br.PublishedSHA == "" {
		return nil, fmt.Errorf("task %s is blocked until CI is green but has no published head to query; publish it again with `mill review approve %s`", id, id)
	}
	rec, found, err := Latest(ctx, o.Store, id)
	if err != nil {
		return nil, err
	}
	if !Due(rec, found, br.PublishedSHA, now(), o.Cfg.StatusInterval.Duration) {
		return nil, nil
	}
	doc, err := hook.Build(ctx, o.Store, o.Cfg, o.Root, id, hook.EventStatus, "")
	if err != nil {
		return nil, fmt.Errorf("query the CI status of %s: %w", id, err)
	}
	goalID, _ := store.SplitTaskID(id)
	res, err := runner.Run(ctx, hook.EventStatus, goalID, id, doc)
	if err != nil {
		return nil, fmt.Errorf("query the CI status of %s: %w", id, err)
	}
	if res.Skipped || res.Failed() || res.Status == nil {
		return nil, nil
	}
	st := res.Status
	if found && unchanged(rec, doc.HeadSHA, *st) {
		return nil, nil
	}
	checks := st.Checks
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	c := Change{TaskID: id, SHA: doc.HeadSHA, State: st.State, URL: st.URL, Checks: checks}
	if found {
		c.Previous = rec.State
	}
	if _, err := o.Store.AppendEvent(ctx, Event, goalID, id, eventData(c.SHA, *st, c.Checks)); err != nil {
		return nil, fmt.Errorf("record the CI status %s of %s: %w", c.State, id, err)
	}
	if blocked {
		// Only clearing the block moves a blocked task on.
		return &c, nil
	}
	if _, err := setStatus(ctx, o.Store, id, c.SHA, c.State); err != nil {
		return &c, err
	}
	return &c, nil
}

// blockedTasks lists the ids of the blocked tasks waiting for green CI (of goal when set) that
// are not in published, in id order.
func blockedTasks(ctx context.Context, s *store.Store, root, goal string, published []string) ([]string, error) {
	tasks, err := s.BlockedUntilCIGreen(ctx, root)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, t := range tasks {
		if g, _ := store.SplitTaskID(t.ID); goal != "" && g != goal || slices.Contains(published, t.ID) {
			continue
		}
		ids = append(ids, t.ID)
	}
	return ids, nil
}

// TaskError is why Poll could not query or record the CI status of one task, or ApplyRecorded
// could not apply it. Err names the task.
type TaskError struct {
	TaskID string
	Err    error
}

func (e *TaskError) Error() string { return e.Err.Error() }

func (e *TaskError) Unwrap() error { return e.Err }

// ReportFailures handles the error of a Poll for a pass that goes on without the tasks it
// failed for: it writes one line per failed task to stderr (to out when that is nil) and
// returns the tasks. An error that is not only about single tasks, and any error once ctx is
// cancelled, is returned instead, with nothing written: it ends the pass.
func ReportFailures(ctx context.Context, err error, stderr, out io.Writer) (failed []string, _ error) {
	if err == nil || ctx.Err() != nil {
		return nil, err
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return nil, err
	}
	for _, e := range joined.Unwrap() {
		var te *TaskError
		if !errors.As(e, &te) {
			return nil, err
		}
		failed = append(failed, te.TaskID)
	}
	w := stderr
	if w == nil {
		w = out
	}
	if w == nil {
		w = os.Stderr
	}
	for _, e := range joined.Unwrap() {
		fmt.Fprintf(w, "CI status query: %v\n", e)
	}
	return failed, nil
}

// line is "<task>: CI <state> at <sha8>[: <failing checks>][ <url>]".
func line(c Change) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s: CI %s at %s", c.TaskID, c.State, strx.Short(c.SHA))
	var names []string
	for _, ch := range FailingChecks(Record{Checks: c.Checks}) {
		names = append(names, ch.Name)
	}
	if len(names) > 0 {
		b.WriteString(": " + strings.Join(names, ", "))
	}
	if c.URL != "" {
		b.WriteString(" " + c.URL)
	}
	return b.String()
}

// publishedTasks lists the tasks in any published status (so not landed), of goal when set, ordered by
// their first task-published event. bad holds a *TaskError for each one that cannot be ordered.
func publishedTasks(ctx context.Context, s *store.Store, goal string) (ids []string, bad []error, err error) {
	tasks, err := s.PublishedSummaries(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("list the published tasks: %w", err)
	}
	type entry struct {
		id  string
		seq int64
	}
	var es []entry
	for _, t := range tasks {
		if g, _ := store.SplitTaskID(t.ID); goal != "" && g != goal {
			continue
		}
		evs, err := s.TaskEvents(ctx, t.ID)
		if err != nil {
			err = fmt.Errorf("read the events of %s to order the published tasks: %w", t.ID, err)
			if ctx.Err() != nil {
				return nil, nil, err
			}
			bad = append(bad, &TaskError{TaskID: t.ID, Err: err})
			continue
		}
		seq := int64(-1)
		for _, e := range evs {
			if e.Kind == publishedEvent {
				seq = e.Seq
				break
			}
		}
		if seq < 0 {
			bad = append(bad, &TaskError{TaskID: t.ID, Err: fmt.Errorf("task %s is published but has no %s event; publish it again with `mill review approve %s`", t.ID, publishedEvent, t.ID)})
			continue
		}
		es = append(es, entry{t.ID, seq})
	}
	sort.Slice(es, func(i, j int) bool { return es[i].seq < es[j].seq })
	ids = make([]string, len(es))
	for i, e := range es {
		ids[i] = e.id
	}
	return ids, bad, nil
}
