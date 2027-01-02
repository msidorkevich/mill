package waits

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// combinedActivity ends the claim activity of a process running the combined check.
const combinedActivity = "combined check"

// awaited names what the dead wait w is for, as it reads after "waits for".
func awaited(w store.Wait) string {
	tasks := strings.Join(w.Tasks, ", ")
	switch w.Kind {
	case store.WaitCommand:
		if w.For == store.CommandGate {
			return "a re-gate"
		}
		return fmt.Sprintf("its %s command", w.For)
	case store.WaitCIRun:
		return "the CI of " + strx.Short(w.Head)
	case store.WaitPRMerge:
		return fmt.Sprintf("the PR of %s to merge", tasks)
	case store.WaitCombined:
		return "a combined check with " + tasks
	case store.WaitBaseRed:
		return "a green CI of " + w.Ref
	case store.WaitTask:
		if w.For == store.WaitForCIFix {
			return "the CI fix of " + tasks
		}
		return tasks + " to finish"
	case store.WaitParent:
		switch w.For {
		case store.WaitForLand:
			return tasks + " to land"
		case store.WaitForPublish:
			return tasks + " to publish"
		case store.WaitForPublishChanges:
			return tasks + " to publish its new changes"
		case store.WaitForRestack:
			if w.Ref != "" {
				return w.Ref + " to be restacked"
			}
			return "a restack onto " + tasks
		case store.WaitForRedo:
			return tasks + " to be published again"
		}
	}
	return w.Key()
}

// dead says why nothing will end the wait w of task t, "" while something still can. A wait
// whose end mill does not decide (a slot, a hold, a budget, a block, a pass, the operator) is
// never dead.
func (d deriver) dead(ctx context.Context, t store.Task, w store.Wait) (string, error) {
	switch w.Kind {
	case store.WaitCommand:
		if _, ok := d.claims[t.ID]; ok {
			return "", nil
		}
		return d.noCommand(ctx, w.For, t.ID, w.Head)
	case store.WaitCIRun:
		return d.noCIRun(ctx, t.ID, w.Head)
	case store.WaitPRMerge:
		return d.gone(ctx, w.Tasks)
	case store.WaitParent:
		return d.deadParent(ctx, w)
	case store.WaitTask:
		return d.deadTask(ctx, w)
	case store.WaitBaseRed:
		b, ok, err := d.s.BaseCI(ctx, t.Repo.Root)
		if err != nil || ok && b.State == store.BaseCIRed && b.HeadSHA == w.Head {
			return "", err
		}
		return "its CI is not red at " + strx.ShortN(w.Head, 7), nil
	case store.WaitCombined:
		return d.deadCombined(ctx, t, w)
	}
	return "", nil
}

// noCommand says that no command of kind for task id is queued or running, "" when one is. A
// gate counts only when it gates commit head, unless head is "".
func (d deriver) noCommand(ctx context.Context, kind, id, head string) (string, error) {
	q, err := d.s.CommandQueue(ctx)
	if err != nil {
		return "", err
	}
	for _, c := range q {
		if c.Kind != kind || c.TaskID != id {
			continue
		}
		if kind != store.CommandGate || head == "" {
			return "", nil
		}
		var in gatecmd.Input
		if err := json.Unmarshal(c.Input, &in); err != nil {
			return "", fmt.Errorf("the input of gate command %d of %s is unreadable: %w; check the mill database", c.ID, id, err)
		}
		if in.Commit == head {
			return "", nil
		}
	}
	if kind == store.CommandGate {
		return "no gate is queued", nil
	}
	return fmt.Sprintf("no %s command is queued", kind), nil
}

// noCIRun says that the published commit head of task id had no CI run within the grace after
// its push, "" when it had one or still may.
func (d deriver) noCIRun(ctx context.Context, id, head string) (string, error) {
	if d.opts.Now == nil {
		return "", nil
	}
	nr, none, err := cistatus.NoRunSincePush(ctx, d.s, id, d.opts.Now(), d.opts.CIStartGrace)
	if err != nil || !none || nr.SHA != head {
		return "", err
	}
	return "no run started since its push", nil
}

// deadParent is dead for a WaitParent.
func (d deriver) deadParent(ctx context.Context, w store.Wait) (string, error) {
	switch w.For {
	case store.WaitForLand, store.WaitForPublish, store.WaitForPublishChanges, store.WaitForRedo:
		return d.gone(ctx, w.Tasks)
	case store.WaitForRestack:
		switch {
		case w.Ref != "":
			return d.gone(ctx, []string{w.Ref})
		case w.Base != "":
			// It waits to be moved onto the base branch, which a landed parent is the reason for.
			return "", nil
		}
		return d.gone(ctx, w.Tasks)
	}
	return "", nil
}

// gone says that all of the tasks ids landed or that one of them was dropped, "" otherwise:
// what a task waits for all of them to do never happens then.
func (d deriver) gone(ctx context.Context, ids []string) (string, error) {
	landed := 0
	for _, id := range ids {
		t, err := d.s.GetTask(ctx, id)
		if err != nil {
			return "", fmt.Errorf("read task %s: %w", id, err)
		}
		switch {
		case t.Status == store.TaskDropped && len(ids) == 1:
			return "it was dropped", nil
		case t.Status == store.TaskDropped:
			return id + " was dropped", nil
		case t.Status == store.TaskLanded:
			landed++
		}
	}
	switch {
	case landed == 0 || landed < len(ids):
		return "", nil
	case landed == 1:
		return "it landed", nil
	}
	return "they all landed", nil
}

// deadTask is dead for a WaitTask.
func (d deriver) deadTask(ctx context.Context, w store.Wait) (string, error) {
	if len(w.Tasks) == 0 {
		return "", nil
	}
	id := w.Tasks[0]
	if w.For == store.WaitForCIFix {
		return d.noCommand(ctx, store.CommandCIFix, id, "")
	}
	t, err := d.s.GetTask(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read task %s: %w", id, err)
	}
	if t.Status == store.TaskRunning {
		return "", nil
	}
	return "it is no longer running", nil
}

// deadCombined is dead for the WaitCombined w of task t. The wait is alive while a combined
// check runs; otherwise it is dead when a next check cannot take one of its tasks, or when the
// last check of their heads did not cover them green, as an unchanged check is not repeated.
func (d deriver) deadCombined(ctx context.Context, t store.Task, w store.Wait) (string, error) {
	running, err := d.combinedRunning(ctx)
	if err != nil || running {
		return "", err
	}
	tasks := []store.Task{t}
	for _, id := range w.Tasks {
		o, err := d.s.GetTask(ctx, id)
		if err != nil {
			return "", fmt.Errorf("read task %s: %w", id, err)
		}
		tasks = append(tasks, o)
	}
	for _, o := range tasks {
		switch {
		case o.Status == store.TaskLanded:
			return o.ID + " landed", nil
		case o.Status != store.TaskVerified && !store.IsPublished(o.Status):
			return fmt.Sprintf("%s is %s", o.ID, o.Status), nil
		}
	}
	heads := map[string]string{}
	for _, o := range tasks {
		br, err := d.branch(ctx, o.ID)
		if err != nil {
			return "", err
		}
		heads[o.ID] = br.HeadSHA
		if br.HeadSHA != "" && br.GateSHA == br.HeadSHA {
			continue
		}
		why, err := d.noCommand(ctx, store.CommandGate, o.ID, "")
		if err != nil {
			return "", err
		}
		if why == "" {
			continue
		}
		if (o.Status == store.TaskCIGreen || o.Status == store.TaskMergeable) && br.PublishedSHA != "" && br.HeadSHA != "" {
			if d.opts.SameTree == nil {
				return "", nil
			}
			same, err := d.opts.SameTree(ctx, br.PublishedSHA, br.HeadSHA)
			if err != nil {
				return "", fmt.Errorf("compare the trees of the published commit %s and the head %s of %s: %w",
					strx.Short(br.PublishedSHA), strx.Short(br.HeadSHA), o.ID, err)
			}
			if same {
				continue
			}
		}
		return fmt.Sprintf("%s is not gated at its head and %s", o.ID, why), nil
	}
	heads[t.ID] = w.Head
	return d.notCovered(ctx, t.ID, heads, w.Base)
}

// combinedRunning reports whether a combined check is in progress: its combined-started event
// is newer than every combined-checked and combined-stopped event, and either the activity of
// a live claim ends in "combined check" or the process that recorded the start still runs (the
// check holds no claim while it waits for a gate slot). It is the rule of the dashboard's
// combined check row.
func (d deriver) combinedRunning(ctx context.Context) (bool, error) {
	start, ok, err := d.s.LatestEvent(ctx, "combined-started")
	if err != nil || !ok {
		return false, err
	}
	for _, kind := range []string{"combined-checked", "combined-stopped"} {
		end, ok, err := d.s.LatestEvent(ctx, kind)
		if err != nil {
			return false, err
		}
		if ok && end.Seq > start.Seq {
			return false, nil
		}
	}
	var data store.CombinedStartedData
	if err := json.Unmarshal(start.Data, &data); err != nil {
		return false, fmt.Errorf("%s event %d is unreadable: %w; check the mill database", start.Kind, start.Seq, err)
	}
	for _, c := range d.claims {
		if strings.HasSuffix(c.Activity, combinedActivity) {
			return true, nil
		}
	}
	alive, err := d.s.ClaimerAlive(ctx, store.Claimer{Owner: data.Owner, PID: data.PID, Command: data.Command, Executable: data.Executable})
	if err != nil {
		return false, fmt.Errorf("tell whether the combined check started at %s still runs: %w", data.StartedAt, err)
	}
	return alive, nil
}

// notCovered says that the newest combined-checked event which checked every task of heads at
// its head on base did not cover them green (see store.GreenCombinedCovers), "" when it did or
// there is none. Task id is one of heads.
func (d deriver) notCovered(ctx context.Context, id string, heads map[string]string, base string) (string, error) {
	if _, ok, err := d.s.LatestEvent(ctx, "combined-checked"); err != nil || !ok {
		return "", err
	}
	// No check took the task before its own first event.
	own, err := d.s.TaskEvents(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the events of %s: %w", id, err)
	}
	q := store.EventQuery{All: true}
	if len(own) > 0 {
		q.After = own[0].Seq
	}
	evs, err := d.s.QueryEvents(ctx, q)
	if err != nil {
		return "", fmt.Errorf("read the combined-checked events: %w", err)
	}
	for _, e := range slices.Backward(evs) {
		if e.Kind != "combined-checked" {
			continue
		}
		var data store.CombinedCheckedData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return "", fmt.Errorf("%s event %d is unreadable: %w; check the mill database", e.Kind, e.Seq, err)
		}
		if data.Base != base || !checkedAt(data.Heads, heads) {
			continue
		}
		green, err := coversGreen(data, heads)
		if err != nil {
			return "", fmt.Errorf("the probes of %s event %d are unreadable: %w; check the mill database", e.Kind, e.Seq, err)
		}
		if green {
			return "", nil
		}
		return "the last check of these heads was not green", nil
	}
	return "", nil
}

// checkedAt reports whether checked has every task of heads at its head.
func checkedAt(checked, heads map[string]string) bool {
	for id, h := range heads {
		if got, ok := checked[id]; !ok || got != h {
			return false
		}
	}
	return true
}

// coversGreen reports whether the check data is green, or red with a green probe that merged
// every task of heads.
func coversGreen(data store.CombinedCheckedData, heads map[string]string) (bool, error) {
	if data.Result != "red" || len(data.Probes) == 0 {
		return data.Result == "green", nil
	}
	var probes []struct {
		Branches []string `json:"branches"`
		Result   string   `json:"result"`
	}
	if err := json.Unmarshal(data.Probes, &probes); err != nil {
		return false, err
	}
	for _, p := range probes {
		merged := 0
		for id := range heads {
			if slices.Contains(p.Branches, id) {
				merged++
			}
		}
		if p.Result == "green" && merged == len(heads) {
			return true, nil
		}
	}
	return false, nil
}
