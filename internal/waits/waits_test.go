package waits

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// wdrSHA is the published commit of the tests' published tasks.
const wdrSHA = "1111111111111111111111111111111111111111"

// wdrFixture is a store with goal g1: p and q have no dependency, t depends on both.
type wdrFixture struct {
	t *testing.T
	s *store.Store
	// alive is whether the process of every claim is alive.
	alive bool
}

func wdrNew(t *testing.T) *wdrFixture {
	t.Helper()
	f := &wdrFixture{t: t, alive: true}
	s, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return f.alive, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	f.s = s
	g, err := s.CreateGoal(t.Context(), "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	// t comes first, so that the order of the plan is not the order of the ids.
	p := plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{
		wdrSpec("t", "p", "q"), wdrSpec("q"), wdrSpec("p")}}
	f.must(s.ApproveGoal(t.Context(), g.ID, p))
	return f
}

func wdrSpec(id string, deps ...string) taskspec.Spec {
	return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: id, Acceptance: []string{id},
		Checks: []string{}, Owns: []string{id + ".txt"}, Size: "S", DependsOn: deps}
}

func (f *wdrFixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *wdrFixture) status(status string, ids ...string) {
	f.t.Helper()
	for _, id := range ids {
		storetest.SetStatus(f.t, f.s, id, status)
	}
}

// published gives id the published commit wdrSHA and the published status.
func (f *wdrFixture) published(id, status string) {
	f.t.Helper()
	f.must(f.s.SaveBranch(f.t.Context(), store.Branch{TaskID: id, Name: "mill/" + id, HeadSHA: "h",
		PublishedRef: "review/" + id, PublishedSHA: wdrSHA}))
	f.status(status, id)
}

func (f *wdrFixture) event(kind, id string, data any) {
	f.t.Helper()
	_, err := f.s.AppendEvent(f.t.Context(), kind, "g1", id, data)
	f.must(err)
}

func (f *wdrFixture) ci(id, sha, state string) {
	f.t.Helper()
	f.event("ci-status", id, map[string]any{"sha": sha, "state": state, "checks": []any{}})
}

func (f *wdrFixture) ready(id, sha string) {
	f.t.Helper()
	f.event("marked-ready", id, store.MarkedReadyData{Head: sha})
}

func (f *wdrFixture) block(id, reason string, c store.BlockClear) {
	f.t.Helper()
	f.must(f.s.BlockWithClear(f.t.Context(), id, reason, c))
}

// slot claims id and has the claim wait for a gate slot.
func (f *wdrFixture) slot(id string) {
	f.t.Helper()
	c := store.Claimer{Owner: "keep-owner", PID: 42, Command: "keep", Executable: "mill"}
	f.must(f.s.ClaimTasks(f.t.Context(), c, []string{id}))
	f.must(f.s.SetMovePhase(f.t.Context(), id, store.MovePhaseWaitingForSlot, ""))
}

// approved verifies and approves id, which then waits on w in the approval queue.
func (f *wdrFixture) approved(id string, w store.Wait) {
	f.t.Helper()
	f.status(store.TaskVerified, id)
	f.must(f.s.ApproveTask(f.t.Context(), id, 1))
	_, err := f.s.RecordApprovalWait(f.t.Context(), id, 1, w)
	f.must(err)
}

func (f *wdrFixture) restackWait(id string) {
	f.t.Helper()
	f.must(f.s.SetRestackWait(f.t.Context(), id, "a parent has not moved"))
}

func (f *wdrFixture) all() []TaskWait {
	f.t.Helper()
	ws, err := All(f.t.Context(), f.s, Options{})
	f.must(err)
	return ws
}

// want checks that id is the only task that waits, on w, and that All and Of agree on it; the
// zero w means that no task waits.
func (f *wdrFixture) want(id string, w store.Wait) {
	f.t.Helper()
	ws := f.all()
	one, ok, err := Of(f.t.Context(), f.s, id, Options{})
	f.must(err)
	if w.IsZero() {
		if len(ws) != 0 || ok {
			f.t.Fatalf("All = %+v, Of(%s) = %+v, %v; want no wait", ws, id, one, ok)
		}
		return
	}
	if len(ws) != 1 || ws[0].TaskID != id || !ws[0].Wait.Equal(w) {
		f.t.Fatalf("All = %+v, want only %s waiting on %+v", ws, id, w)
	}
	task, err := f.s.GetTask(f.t.Context(), id)
	f.must(err)
	if ws[0].Status != task.Status || ws[0].Text() != w.Text() {
		f.t.Errorf("All = %+v with text %q, want status %s and text %q", ws[0], ws[0].Text(), task.Status, w.Text())
	}
	if !ok || one.TaskID != id || one.Status != ws[0].Status || !one.Wait.Equal(w) {
		f.t.Errorf("Of(%s) = %+v, %v; want %+v as All gives", id, one, ok, ws[0])
	}
}

func TestWaitsDeriveFirstRuleThatApplies(t *testing.T) {
	t.Parallel()
	const id = "g1/t"
	recorded := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2}
	queued := store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g1/q"}}
	restack := store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{"g1/p"}}
	slot := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotGates}
	ciRun := store.Wait{Kind: store.WaitCIRun, Head: wdrSHA}
	landed := func(f *wdrFixture) { f.status(store.TaskLanded, "g1/p", "g1/q") }
	for _, c := range []struct {
		name  string
		setup func(f *wdrFixture)
		want  store.Wait
	}{
		{"recorded wait of a pending task before its restack and its claim", func(f *wdrFixture) {
			f.restackWait(id)
			f.slot(id)
			f.must(f.s.SetWait(f.t.Context(), id, recorded))
		}, recorded},
		{"recorded wait of a ci-green task before its parents", func(f *wdrFixture) {
			f.published(id, store.TaskCIGreen)
			f.must(f.s.SetWait(f.t.Context(), id, recorded))
		}, recorded},
		{"block before the claim", func(f *wdrFixture) {
			f.status(store.TaskVerified, id)
			f.slot(id)
			f.block(id, "no", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/x"})
		}, store.Wait{Kind: store.WaitBlock, For: store.ClearTaskLands, Ref: "g1/x"}},
		{"approval queue before the restack", func(f *wdrFixture) {
			f.approved(id, queued)
			f.restackWait(id)
		}, queued},
		{"restack before the claim and the parents", func(f *wdrFixture) {
			f.published(id, store.TaskPublished)
			f.restackWait(id)
			f.slot(id)
		}, restack},
		{"gate slot before the parents", func(f *wdrFixture) {
			f.published(id, store.TaskPublished)
			f.slot(id)
		}, slot},
		{"unlanded parents before CI", func(f *wdrFixture) {
			f.published(id, store.TaskPublished)
		}, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/p", "g1/q"}}},
		{"only the parents that have not landed", func(f *wdrFixture) {
			f.status(store.TaskLanded, "g1/p")
			f.published(id, store.TaskPublished)
		}, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/q"}}},
		{"CI run before the merge", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskCIGreen)
			f.ci(id, wdrSHA, "pending")
			f.ready(id, wdrSHA)
		}, ciRun},
		{"merge of the PR marked ready", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskCIGreen)
			f.ci(id, wdrSHA, "success")
			f.ready(id, wdrSHA)
		}, store.Wait{Kind: store.WaitPRMerge, Tasks: []string{id}}},
		{"merge of the PR of a mergeable task", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskMergeable)
			f.ci(id, wdrSHA, "success")
			f.ready(id, wdrSHA)
		}, store.Wait{Kind: store.WaitPRMerge, Tasks: []string{id}}},
		{"unlanded parents of a mergeable task before the merge", func(f *wdrFixture) {
			f.published(id, store.TaskMergeable)
			f.ci(id, wdrSHA, "success")
			f.ready(id, wdrSHA)
		}, store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/p", "g1/q"}}},
		{"CI run of a mergeable task before the merge", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskMergeable)
			f.ci(id, wdrSHA, "pending")
			f.ready(id, wdrSHA)
		}, ciRun},
		{"nothing when marked ready at an older commit", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskCIGreen)
			f.ready(id, "old")
			f.ci(id, wdrSHA, "success")
		}, store.Wait{}},
		{"nothing for a red task", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskCIRed)
			f.ci(id, wdrSHA, "failure")
		}, store.Wait{}},
		{"nothing for an unapproved verified task", func(f *wdrFixture) { f.status(store.TaskVerified, id) }, store.Wait{}},
		{"nothing for a claim in another move phase", func(f *wdrFixture) {
			f.slot(id)
			f.must(f.s.SetMovePhase(f.t.Context(), id, store.MovePhaseGating, ""))
		}, store.Wait{}},
		{"nothing for a dead claim", func(f *wdrFixture) {
			f.slot(id)
			f.alive = false
		}, store.Wait{}},
		{"nothing for finished tasks", func(f *wdrFixture) {
			landed(f)
			f.published(id, store.TaskLanded)
		}, store.Wait{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := wdrNew(t)
			c.setup(f)
			f.want(id, c.want)
		})
	}
}

func TestWaitsDeriveBlockedTaskTexts(t *testing.T) {
	t.Parallel()
	taskLands := store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/x"}
	ciGreen := store.BlockClear{Kind: store.ClearCIGreen, Ref: wdrSHA}
	baseMoved := store.BlockClear{Kind: store.ClearBaseMoved}
	// The reasons name other conditions than the recorded ones: they decide nothing.
	const reason = "task budget cannot cover another run"
	for _, c := range []struct {
		name  string
		clear store.BlockClear
		kind  string
		ref   string
		text  string
	}{
		{"budget", store.BlockClear{Kind: store.ClearBudget, Ref: "g1/p"}, store.WaitBudget, "g1/p", "its budget"},
		{"task lands", taskLands, store.WaitBlock, "g1/x", blockclear.Describe(taskLands)},
		{"CI green", ciGreen, store.WaitBlock, wdrSHA, blockclear.Describe(ciGreen)},
		{"base moved", baseMoved, store.WaitBlock, "", blockclear.Describe(baseMoved)},
		{"operator", store.BlockClear{Kind: store.ClearOperator}, store.WaitOperator, "", "the operator: " + reason},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := wdrNew(t)
			f.block("g1/p", reason, c.clear)
			ws := f.all()
			if len(ws) != 1 || ws[0].TaskID != "g1/p" || ws[0].Status != store.TaskBlocked ||
				ws[0].Wait.Kind != c.kind || ws[0].Wait.Ref != c.ref || ws[0].Text() != c.text {
				t.Fatalf("All = %+v, want g1/p on %s %q with text %q", ws, c.kind, c.ref, c.text)
			}
			f.want("g1/p", ws[0].Wait)
		})
	}
}

func TestWaitsDeriveCIRunUntilFinalAtPublishedCommit(t *testing.T) {
	t.Parallel()
	f := wdrNew(t)
	const id = "g1/p"
	waiting := store.Wait{Kind: store.WaitCIRun, Head: wdrSHA}
	f.published(id, store.TaskPublished)
	f.want(id, waiting)
	f.ci(id, "older", "success")
	f.want(id, waiting)
	f.ci(id, wdrSHA, "pending")
	f.want(id, waiting)
	f.ci(id, wdrSHA, "success")
	f.want(id, store.Wait{})
}

func TestWaitsDeriveSortsByTaskIDAndWritesNothing(t *testing.T) {
	t.Parallel()
	f := wdrNew(t)
	f.published("g1/t", store.TaskPublished)
	f.published("g1/q", store.TaskPublished)
	f.restackWait("g1/q")
	f.block("g1/p", "no", store.BlockClear{Kind: store.ClearOperator})
	before := f.dump()
	ws := f.all()
	var ids []string
	for _, w := range ws {
		ids = append(ids, w.TaskID)
		one, ok, err := Of(t.Context(), f.s, w.TaskID, Options{})
		if err != nil || !ok || one.Status != w.Status || !one.Wait.Equal(w.Wait) {
			t.Errorf("Of(%s) = %+v, %v, %v; want %+v as All gives", w.TaskID, one, ok, err, w)
		}
	}
	if got := strings.Join(ids, " "); got != "g1/p g1/q g1/t" {
		t.Errorf("tasks = %q, want each waiting task once, sorted by id", got)
	}
	if after := f.dump(); after != before {
		t.Errorf("deriving the waits changed the store:\n%s\nwas:\n%s", after, before)
	}
}

// dump is every row of every table of the store.
func (f *wdrFixture) dump() string {
	f.t.Helper()
	tables := f.rows(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if len(tables) == 0 {
		f.t.Fatal("the store has no tables")
	}
	var b strings.Builder
	for _, name := range tables {
		fmt.Fprintf(&b, "%s: %s\n", name, strings.Join(f.rows(`SELECT * FROM "`+name+`"`), "\n"))
	}
	return b.String()
}

// rows is each row of query q as text.
func (f *wdrFixture) rows(q string) []string {
	f.t.Helper()
	rows, err := f.s.DB().QueryContext(f.t.Context(), q)
	f.must(err)
	defer rows.Close()
	cols, err := rows.Columns()
	f.must(err)
	var out []string
	for rows.Next() {
		vals, ptrs := make([]any, len(cols)), make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		f.must(rows.Scan(ptrs...))
		out = append(out, strings.TrimSuffix(fmt.Sprintln(vals...), "\n"))
	}
	f.must(rows.Err())
	return out
}

func TestWaitsDeriveErrorsNameWhatCouldNotBeRead(t *testing.T) {
	t.Parallel()
	f := wdrNew(t)
	if _, _, err := Of(t.Context(), f.s, "g1/missing", Options{}); !errors.Is(err, store.ErrNotFound) || !strings.Contains(err.Error(), "g1/missing") {
		t.Errorf("Of an unknown task: %v, want not found naming it", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := All(ctx, f.s, Options{}); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "list the tasks") {
		t.Errorf("All with a cancelled context: %v, want an error that says the tasks could not be listed", err)
	}
}
