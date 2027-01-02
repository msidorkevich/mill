package waits

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// wddBase is the base tip of the tests' combined checks, wddGrace their CI start grace.
const (
	wddBase  = "base1"
	wddGrace = 10 * time.Minute
)

// wddPushed is the time of every event of a wdrFixture.
var wddPushed = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

// wddOptions are options an hour after the events, with trees that differ.
func wddOptions() Options {
	return Options{
		Now:          func() time.Time { return wddPushed.Add(time.Hour) },
		CIStartGrace: wddGrace,
		SameTree:     func(context.Context, string, string) (bool, error) { return false, nil },
	}
}

// wddWant checks that All and Of give id a wait that is dead with text, or alive with the text
// of its live wait when text is "".
func wddWant(f *wdrFixture, id string, o Options, text string) {
	f.t.Helper()
	ws, err := All(f.t.Context(), f.s, o)
	f.must(err)
	one, ok, err := Of(f.t.Context(), f.s, id, o)
	f.must(err)
	if !ok {
		f.t.Fatalf("Of(%s): no wait, want one", id)
	}
	found := false
	for _, w := range ws {
		if w.TaskID != id {
			continue
		}
		found = true
		if w.Dead != one.Dead || w.Text() != one.Text() {
			f.t.Errorf("All gives %+v and Of %+v, want the same", w, one)
		}
	}
	if !found {
		f.t.Errorf("All = %+v, want a wait of %s", ws, id)
	}
	dead := text != ""
	if !dead {
		text = one.Wait.Text()
	}
	if one.Dead != dead || one.Text() != text || (one.Why != "") != dead {
		f.t.Errorf("Of(%s) = %+v with text %q, want dead %v with text %q", id, one, one.Text(), dead, text)
	}
}

// wddError checks that All and Of fail with an error that contains text.
func wddError(f *wdrFixture, id string, o Options, text string) {
	f.t.Helper()
	ws, err := All(f.t.Context(), f.s, o)
	if err == nil || !strings.Contains(err.Error(), text) {
		f.t.Errorf("All = %+v, %v; want an error with %q", ws, err, text)
	}
	if w, ok, err := Of(f.t.Context(), f.s, id, o); err == nil || ok || !strings.Contains(err.Error(), text) {
		f.t.Errorf("Of(%s) = %+v, %v, %v; want an error with %q", id, w, ok, err, text)
	}
}

// wddBranch gives id a branch at head, last gated at gate and published at pub.
func wddBranch(f *wdrFixture, id, head, gate, pub string) {
	f.t.Helper()
	f.must(f.s.SaveBranch(f.t.Context(), store.Branch{TaskID: id, Name: "mill/" + id, HeadSHA: head, GateSHA: gate,
		PublishedRef: "review/" + id, PublishedSHA: pub}))
}

func wddSetWait(f *wdrFixture, id string, w store.Wait) {
	f.t.Helper()
	f.must(f.s.SetWait(f.t.Context(), id, w))
}

// wddQueue queues a command of kind for id with input and returns its id.
func wddQueue(f *wdrFixture, kind, id, input string) int64 {
	f.t.Helper()
	n, queued, err := f.s.QueueCommand(f.t.Context(), store.QueueSpec{Kind: kind, TaskID: id,
		Input: json.RawMessage(input), Reason: "test"}, wddPushed)
	f.must(err)
	if !queued {
		f.t.Fatalf("the %s command of %s was not queued", kind, id)
	}
	return n
}

// wddStart has the queued command n running.
func wddStart(f *wdrFixture, n int64) {
	f.t.Helper()
	c, ok, err := f.s.ClaimCommand(f.t.Context(), store.Claimer{Owner: "o", PID: 42, Command: "keep", Executable: "mill"}, wddPushed)
	f.must(err)
	if !ok || c.ID != n || c.State != store.CommandRunning {
		f.t.Fatalf("ClaimCommand = %+v, %v; want command %d running", c, ok, n)
	}
}

func TestDeadWaitForReGateOfGatedHead(t *testing.T) {
	t.Parallel()
	const id = "g1/p"
	const dead = "waits for a re-gate, but no gate is queued"
	setup := func(t *testing.T) *wdrFixture {
		f := wdrNew(t)
		wddBranch(f, id, "h1", "h1", wdrSHA)
		f.status(store.TaskCIGreen, id)
		wddSetWait(f, id, store.Wait{Kind: store.WaitCommand, For: store.CommandGate, Head: "h1", Ref: "7"})
		return f
	}
	t.Run("no gate, then queued, running and ended", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		wddWant(f, id, wddOptions(), dead)
		n := wddQueue(f, store.CommandGate, id, `{"commit":"h1"}`)
		wddWant(f, id, wddOptions(), "")
		wddStart(f, n)
		wddWant(f, id, wddOptions(), "")
		f.must(f.s.FinishCommand(t.Context(), n, store.CommandDone, "passed", "", wddPushed))
		wddWant(f, id, wddOptions(), dead)
	})
	t.Run("only gates of another commit or task", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		wddQueue(f, store.CommandGate, id, `{"commit":"h0"}`)
		wddQueue(f, store.CommandGate, "g1/q", `{"commit":"h1"}`)
		wddWant(f, id, wddOptions(), dead)
	})
	t.Run("claimed by a live process", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		f.slot(id)
		wddWant(f, id, wddOptions(), "")
		f.alive = false
		wddWant(f, id, wddOptions(), dead)
	})
	t.Run("another kind of command", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		wddSetWait(f, id, store.Wait{Kind: store.WaitCommand, For: store.CommandRetryHeld})
		wddWant(f, id, wddOptions(), "waits for its retry-held command, but no retry-held command is queued")
		wddQueue(f, store.CommandRetryHeld, id, "")
		wddWant(f, id, wddOptions(), "")
	})
	t.Run("unreadable input of a gate", func(t *testing.T) {
		t.Parallel()
		f := setup(t)
		wddQueue(f, store.CommandGate, id, `{"commit":5}`)
		wddError(f, id, wddOptions(), "input of gate command")
	})
}

func TestDeadWaitForParentThatIsGone(t *testing.T) {
	t.Parallel()
	const id = "g1/t"
	p := []string{"g1/p"}
	parent := func(what string, tasks ...string) store.Wait {
		return store.Wait{Kind: store.WaitParent, For: what, Tasks: tasks}
	}
	for _, c := range []struct {
		name string
		wait store.Wait
		what string
	}{
		{"land", parent(store.WaitForLand, p...), "g1/p to land"},
		{"publish", parent(store.WaitForPublish, p...), "g1/p to publish"},
		{"publish changes", parent(store.WaitForPublishChanges, p...), "g1/p to publish its new changes"},
		{"restack onto it", parent(store.WaitForRestack, p...), "a restack onto g1/p"},
		{"restack of it", store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Ref: "g1/p"}, "g1/p to be restacked"},
		{"redo", parent(store.WaitForRedo, p...), "g1/p to be published again"},
		{"merge", store.Wait{Kind: store.WaitPRMerge, Tasks: p}, "the PR of g1/p to merge"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := wdrNew(t)
			f.approved(id, c.wait)
			wddWant(f, id, wddOptions(), "")
			f.status(store.TaskPublished, "g1/p")
			wddWant(f, id, wddOptions(), "")
			f.status(store.TaskLanded, "g1/p")
			wddWant(f, id, wddOptions(), "waits for "+c.what+", but it landed")

			// Only a task without dependents that still need it can be dropped.
			f = wdrNew(t)
			f.approved("g1/q", c.wait)
			f.status(store.TaskDropped, id, "g1/p")
			wddWant(f, "g1/q", wddOptions(), "waits for "+c.what+", but it was dropped")
		})
	}
	t.Run("several", func(t *testing.T) {
		t.Parallel()
		f := wdrNew(t)
		f.approved(id, parent(store.WaitForLand, "g1/p", "g1/q"))
		f.status(store.TaskLanded, "g1/p")
		wddWant(f, id, wddOptions(), "")
		f.status(store.TaskLanded, "g1/q")
		wddWant(f, id, wddOptions(), "waits for g1/p, g1/q to land, but they all landed")
	})
	t.Run("one of several dropped", func(t *testing.T) {
		t.Parallel()
		f := wdrNew(t)
		f.approved("g1/q", parent(store.WaitForLand, "g1/p", id))
		f.status(store.TaskDropped, id)
		wddWant(f, "g1/q", wddOptions(), "waits for g1/p, g1/t to land, but g1/t was dropped")
	})
	t.Run("move onto the base after the parent landed", func(t *testing.T) {
		t.Parallel()
		f := wdrNew(t)
		f.status(store.TaskLanded, "g1/p")
		f.approved(id, store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "master", Tasks: p})
		wddWant(f, id, wddOptions(), "")
	})
	t.Run("unknown parent", func(t *testing.T) {
		t.Parallel()
		f := wdrNew(t)
		f.approved(id, parent(store.WaitForPublish, "g1/missing"))
		wddError(f, id, wddOptions(), "g1/missing")
	})
}

func TestDeadWaitNotForRestackRetriedAfterParentLanded(t *testing.T) {
	t.Parallel()
	const id = "g1/t" // depends on g1/p, then g1/q
	f := wdrNew(t)
	f.status(store.TaskVerified, id)
	f.restackWait(id)
	want := func(w store.Wait) {
		t.Helper()
		wddWant(f, id, wddOptions(), "")
		got, _, err := Of(t.Context(), f.s, id, wddOptions())
		f.must(err)
		if !got.Wait.Equal(w) {
			t.Errorf("Of(%s) = %+v, want it to wait on %+v", id, got, w)
		}
	}
	restack := func(onto string) store.Wait {
		return store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{onto}}
	}
	f.status(store.TaskPublished, "g1/p", "g1/q")
	want(restack("g1/p"))
	f.status(store.TaskLanded, "g1/p")
	want(restack("g1/q"))
	// Every pass retries the restack, also once no parent is left to move.
	f.status(store.TaskLanded, "g1/q")
	want(store.Wait{Kind: store.WaitPass})
}

func TestDeadWaitForCIRunAfterGrace(t *testing.T) {
	t.Parallel()
	const id = "g1/p"
	f := wdrNew(t)
	f.published(id, store.TaskPublished)
	wddError(f, id, wddOptions(), "task-published")
	f.event("task-published", id, map[string]any{"sha": wdrSHA})
	o := wddOptions()
	o.Now = func() time.Time { return wddPushed.Add(wddGrace) }
	wddWant(f, id, o, "")
	wddWant(f, id, wddOptions(), "waits for the CI of 11111111, but no run started since its push")
	f.ci(id, "older", "pending")
	wddWant(f, id, wddOptions(), "waits for the CI of 11111111, but no run started since its push")
	f.ci(id, wdrSHA, "pending")
	wddWant(f, id, wddOptions(), "")
}

func TestDeadWaitForTaskThatStopped(t *testing.T) {
	t.Parallel()
	const id = "g1/p"
	f := wdrNew(t)
	f.status(store.TaskRunning, "g1/q")
	wddSetWait(f, id, store.Wait{Kind: store.WaitTask, Tasks: []string{"g1/q"}, Detail: "a.go"})
	wddWant(f, id, wddOptions(), "")
	f.status(store.TaskVerified, "g1/q")
	wddWant(f, id, wddOptions(), "waits for g1/q to finish, but it is no longer running")

	wddSetWait(f, id, store.Wait{Kind: store.WaitTask, Tasks: []string{"g1/q"}, For: store.WaitForCIFix})
	wddWant(f, id, wddOptions(), "waits for the CI fix of g1/q, but no ci-fix command is queued")
	n := wddQueue(f, store.CommandCIFix, "g1/q", "")
	wddWant(f, id, wddOptions(), "")
	wddStart(f, n)
	wddWant(f, id, wddOptions(), "")
}

func TestDeadWaitForBaseNoLongerRed(t *testing.T) {
	t.Parallel()
	const id = "g1/p"
	const dead = "waits for a green CI of master, but its CI is not red at abcdef0"
	f := wdrNew(t)
	_, err := f.s.AssignRepo(t.Context(), store.Repo{Root: "/repo"})
	f.must(err)
	record := func(head, state string) {
		t.Helper()
		_, err := f.s.RecordBaseCI(t.Context(), "/repo", store.BaseCI{Branch: "master", HeadSHA: head, State: state})
		f.must(err)
	}
	wddSetWait(f, id, store.Wait{Kind: store.WaitBaseRed, Ref: "master", Head: "abcdef0123"})
	wddWant(f, id, wddOptions(), dead)
	record("abcdef0123", store.BaseCIRed)
	wddWant(f, id, wddOptions(), "")
	record("abcdef0123", store.BaseCIGreen)
	wddWant(f, id, wddOptions(), dead)
	record("other", store.BaseCIRed)
	wddWant(f, id, wddOptions(), dead)
}

// wddDrafts are the ci-green tasks g1/p at head hp and g1/q at hq, each waiting for a combined
// check with the other, last gated at gp and gq.
func wddDrafts(t *testing.T, gp, gq string) *wdrFixture {
	t.Helper()
	f := wdrNew(t)
	wddBranch(f, "g1/p", "hp", gp, "pp")
	wddBranch(f, "g1/q", "hq", gq, "pq")
	f.status(store.TaskCIGreen, "g1/p", "g1/q")
	wddDraftWaits(f)
	return f
}

// wddDraftWaits records the combined waits of the drafts on each other.
func wddDraftWaits(f *wdrFixture) {
	f.t.Helper()
	wddSetWait(f, "g1/p", store.Wait{Kind: store.WaitCombined, Tasks: []string{"g1/q"}, Head: "hp", Base: wddBase, Detail: "a.go"})
	wddSetWait(f, "g1/q", store.Wait{Kind: store.WaitCombined, Tasks: []string{"g1/p"}, Head: "hq", Base: wddBase, Detail: "a.go"})
}

// wddBoth checks both drafts: dead for why, or alive when why is "".
func wddBoth(f *wdrFixture, o Options, why string) {
	f.t.Helper()
	for id, other := range map[string]string{"g1/p": "g1/q", "g1/q": "g1/p"} {
		text := ""
		if why != "" {
			text = "waits for a combined check with " + other + ", but " + strings.ReplaceAll(why, "SELF", id)
		}
		wddWant(f, id, o, text)
	}
}

// wddChecked records a combined check of p at hp and of q at the head q on base.
func wddChecked(f *wdrFixture, q, base, result string, probes any) {
	f.t.Helper()
	f.event("combined-checked", "", map[string]any{"base": base, "result": result, "probes": probes,
		"heads": map[string]string{"g1/p": "hp", "g1/q": q, "g2/x": "hx"}})
}

func wddStarted(f *wdrFixture) {
	f.t.Helper()
	f.event("combined-started", "", store.CombinedStartedData{Owner: "keep-owner", PID: 42, Command: "keep", Executable: "mill"})
}

func TestDeadWaitForCombinedCheckOfUngatedDrafts(t *testing.T) {
	t.Parallel()
	const ungated = "SELF is not gated at its head and no gate is queued"
	t.Run("neither can be checked until a check runs", func(t *testing.T) {
		t.Parallel()
		f := wddDrafts(t, "old", "old")
		wddBoth(f, wddOptions(), ungated)
		wddStarted(f)
		wddBoth(f, wddOptions(), "")
		f.alive = false
		wddBoth(f, wddOptions(), ungated)
		f.alive = true
		f.event("combined-stopped", "", store.CombinedStoppedData{Reason: "stopped"})
		wddBoth(f, wddOptions(), ungated)
	})
	t.Run("both heads gated", func(t *testing.T) {
		t.Parallel()
		wddBoth(wddDrafts(t, "hp", "hq"), Options{}, "")
	})
	t.Run("a gate of each queued", func(t *testing.T) {
		t.Parallel()
		f := wddDrafts(t, "old", "old")
		wddQueue(f, store.CommandGate, "g1/p", `{"commit":"hp"}`)
		wddBoth(f, wddOptions(), "g1/q is not gated at its head and no gate is queued")
		wddQueue(f, store.CommandGate, "g1/q", `{"commit":"hq"}`)
		wddBoth(f, wddOptions(), "")
	})
	t.Run("published trees of the heads", func(t *testing.T) {
		t.Parallel()
		f := wddDrafts(t, "old", "old")
		o := wddOptions()
		o.SameTree = func(_ context.Context, a, b string) (bool, error) {
			return a == "pp" && b == "hp" || a == "pq" && b == "hq", nil
		}
		wddBoth(f, o, "")
		o.SameTree = nil
		wddBoth(f, o, "")
		o.SameTree = func(context.Context, string, string) (bool, error) { return false, errors.New("no such commit") }
		wddError(f, "g1/p", o, "no such commit")
	})
	t.Run("published trees of the heads of mergeable tasks", func(t *testing.T) {
		t.Parallel()
		f := wddDrafts(t, "old", "old")
		f.status(store.TaskMergeable, "g1/p", "g1/q")
		wddDraftWaits(f) // a status change clears the recorded wait
		o := wddOptions()
		o.SameTree = func(_ context.Context, a, b string) (bool, error) {
			return a == "pp" && b == "hp" || a == "pq" && b == "hq", nil
		}
		wddBoth(f, o, "")
		o.SameTree = func(context.Context, string, string) (bool, error) { return false, nil }
		wddBoth(f, o, ungated)
	})
	t.Run("a task that left", func(t *testing.T) {
		t.Parallel()
		f := wddDrafts(t, "hp", "hq")
		f.status(store.TaskLanded, "g1/q")
		wddWant(f, "g1/p", wddOptions(), "waits for a combined check with g1/q, but g1/q landed")
		f = wddDrafts(t, "hp", "hq")
		f.block("g1/q", "no", store.BlockClear{Kind: store.ClearOperator})
		wddWant(f, "g1/p", wddOptions(), "waits for a combined check with g1/q, but g1/q is blocked")
	})
}

func TestDeadWaitForCombinedCheckThatWasNotGreen(t *testing.T) {
	t.Parallel()
	const notGreen = "the last check of these heads was not green"
	f := wddDrafts(t, "hp", "hq")
	wddChecked(f, "hq", "base0", "red", nil)
	wddChecked(f, "hq0", wddBase, "red", nil)
	wddBoth(f, wddOptions(), "")
	wddChecked(f, "hq", wddBase, "red", []map[string]any{
		{"branches": []string{"g1/p"}, "result": "green"}, {"branches": []string{"g1/p", "g1/q"}, "result": "red"}})
	wddBoth(f, wddOptions(), notGreen)
	// A later check of another head says nothing about these.
	wddChecked(f, "hq0", wddBase, "green", nil)
	wddBoth(f, wddOptions(), notGreen)
	// Red for a branch outside them: a probe of both was green.
	wddChecked(f, "hq", wddBase, "red", []map[string]any{{"branches": []string{"g1/p", "g1/q"}, "result": "green"}})
	wddBoth(f, wddOptions(), "")
	wddChecked(f, "hq", wddBase, "red", nil)
	wddBoth(f, wddOptions(), notGreen)
	wddChecked(f, "hq", wddBase, "green", nil)
	wddBoth(f, wddOptions(), "")
}

func TestDeadWaitUnreadableEventIsAnError(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		record func(f *wdrFixture)
		want   string
	}{
		{"start of a check", func(f *wdrFixture) { f.event("combined-started", "", []int{1}) }, "combined-started event"},
		{"result of a check", func(f *wdrFixture) { f.event("combined-checked", "", []int{1}) }, "combined-checked event"},
		{"probes of a check", func(f *wdrFixture) { wddChecked(f, "hq", wddBase, "red", "x") }, "probes of combined-checked event"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := wddDrafts(t, "hp", "hq")
			c.record(f)
			wddError(f, "g1/p", wddOptions(), c.want)
		})
	}
	t.Run("CI status", func(t *testing.T) {
		t.Parallel()
		f := wdrNew(t)
		f.published("g1/p", store.TaskPublished)
		f.event("ci-status", "g1/p", []int{1})
		wddError(f, "g1/p", wddOptions(), "ci-status")
	})
}

func TestDeadWaitLivenessOfProcessUnknownIsAnError(t *testing.T) {
	t.Parallel()
	f := wddDrafts(t, "hp", "hq")
	wddStarted(f)
	rows := f.rows(`SELECT file FROM pragma_database_list WHERE name = 'main'`)
	s, err := store.Open(t.Context(), filepath.Clean(rows[0]), store.Options{
		ClaimAlive: func(store.TaskClaim) (bool, error) { return false, errors.New("no process list") }})
	f.must(err)
	t.Cleanup(func() { s.Close() })
	f.s = s
	wddError(f, "g1/p", wddOptions(), "no process list")
}

func TestDeadWaitNeverForWhatMillDoesNotDecide(t *testing.T) {
	t.Parallel()
	for _, w := range []store.Wait{
		{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2},
		{Kind: store.WaitSlot, Ref: store.WaitSlotGates},
		{Kind: store.WaitHold, Ref: store.WaitHoldHost},
		{Kind: store.WaitBudget, Ref: "g1/p"},
		{Kind: store.WaitBlock, For: store.ClearTaskLands, Ref: "g1/q"},
		{Kind: store.WaitPass},
		{Kind: store.WaitOperator, Detail: "a decision"},
	} {
		t.Run(w.Key(), func(t *testing.T) {
			t.Parallel()
			f := wdrNew(t)
			f.status(store.TaskLanded, "g1/q")
			wddSetWait(f, "g1/p", w)
			wddWant(f, "g1/p", wddOptions(), "")
		})
	}
}
