package cli

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// evcmdLine is one decoded line of mill events.
type evcmdLine struct {
	Schema string          `json:"schema"`
	Seq    int64           `json:"seq"`
	At     time.Time       `json:"at"`
	Kind   string          `json:"kind"`
	GoalID string          `json:"goal_id"`
	TaskID string          `json:"task_id"`
	Data   json.RawMessage `json:"data"`
}

// evcmdEnv returns an Env using the shared store at shared and millisecond polling.
func evcmdEnv(shared string) Env {
	return Env{StorePath: shared, EventsPoll: 2 * time.Millisecond}
}

// evcmdRepo initializes a repository against the shared store at shared, then plans and
// approves plans goals in it, each with tasks a and b. It returns the root and the goal IDs.
func evcmdRepo(t *testing.T, shared string, plans int) (string, []string) {
	t.Helper()
	root := sharedStoreInit(t, shared)
	var ids []string
	for i := 0; i < plans; i++ {
		before := evcmdGoals(t, root, shared)
		if r := runEnv(t, root, evcmdEnv(shared), "plan", "--file", writePlan(t, overlapPlan)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
		for id := range evcmdGoals(t, root, shared) {
			if before[id] {
				continue
			}
			ids = append(ids, id)
			if r := runEnv(t, root, evcmdEnv(shared), "plan", "approve", id); r.code != ExitOK {
				t.Fatalf("plan approve %s: %+v", id, r)
			}
		}
	}
	if len(ids) != plans {
		t.Fatalf("planned %d goals, found %v", plans, ids)
	}
	return root, ids
}

// evcmdGoals returns the set of the IDs of the goals of the repository at root.
func evcmdGoals(t *testing.T, root, shared string) map[string]bool {
	t.Helper()
	r := runEnv(t, root, evcmdEnv(shared), "goal", "list", "--json")
	if r.code != ExitOK {
		t.Fatalf("goal list: %+v", r)
	}
	var doc struct {
		Goals []struct {
			ID string `json:"id"`
		} `json:"goals"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("goal list: %v\n%s", err, r.stdout)
	}
	ids := map[string]bool{}
	for _, g := range doc.Goals {
		ids[g.ID] = true
	}
	return ids
}

// evcmdRun runs mill events with args in root and returns its decoded lines.
func evcmdRun(t *testing.T, root, shared string, args ...string) []evcmdLine {
	t.Helper()
	r := runEnv(t, root, evcmdEnv(shared), append([]string{"events"}, args...)...)
	if r.code != ExitOK {
		t.Fatalf("events %v: %+v", args, r)
	}
	return evcmdParse(t, r.stdout)
}

// evcmdParse decodes every line of out as one event document.
func evcmdParse(t *testing.T, out string) []evcmdLine {
	t.Helper()
	var lines []evcmdLine
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		if l == "" {
			continue
		}
		var ev evcmdLine
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("line %q is not one JSON document: %v", l, err)
		}
		lines = append(lines, ev)
	}
	return lines
}

func TestEventsPrintsOneEventDocumentPerLine(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root, goals := evcmdRepo(t, shared, 1)
	r := runEnv(t, root, evcmdEnv(shared), "events")
	if r.code != ExitOK {
		t.Fatalf("events: %+v", r)
	}
	lines := strings.Split(strings.TrimSuffix(r.stdout, "\n"), "\n")
	if len(lines) < 3 {
		t.Fatalf("want the goal-created and two task-created events, got:\n%s", r.stdout)
	}
	kinds := map[string]int{}
	var last int64
	for _, l := range lines {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(l), &fields); err != nil {
			t.Fatalf("line %q is not one JSON document: %v", l, err)
		}
		for _, f := range []string{"schema", "seq", "at", "kind", "goal_id", "task_id", "data"} {
			if _, ok := fields[f]; !ok {
				t.Errorf("line %q has no field %q", l, f)
			}
		}
		ev := evcmdParse(t, l)[0]
		if ev.Schema != "mill/event@1" {
			t.Errorf("schema = %q, want mill/event@1", ev.Schema)
		}
		if ev.Seq <= last {
			t.Errorf("seq %d after %d: want increasing", ev.Seq, last)
		}
		last = ev.Seq
		if ev.At.IsZero() || !json.Valid(ev.Data) {
			t.Errorf("line %q: want a time and JSON data", l)
		}
		kinds[ev.Kind]++
		if ev.Kind == "goal-created" && ev.GoalID != goals[0] {
			t.Errorf("goal-created goal_id = %q, want %q", ev.GoalID, goals[0])
		}
		if ev.Kind == "task-created" && !strings.HasPrefix(ev.TaskID, goals[0]+"/") {
			t.Errorf("task-created task_id = %q, want a task of %s", ev.TaskID, goals[0])
		}
	}
	if kinds["goal-created"] != 1 || kinds["task-created"] != 2 {
		t.Errorf("kinds = %v, want one goal-created and two task-created", kinds)
	}
	// --json changes nothing.
	if j := runEnv(t, root, evcmdEnv(shared), "events", "--json"); j.code != ExitOK || j.stdout != r.stdout {
		t.Errorf("events --json = %+v, want the same output as events", j)
	}
}

func TestEventsSinceContinuesAfterSequence(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root, _ := evcmdRepo(t, shared, 1)
	all := evcmdRun(t, root, shared)
	if len(all) < 2 {
		t.Fatalf("want at least two events, got %+v", all)
	}
	after := all[0].Seq
	got := evcmdRun(t, root, shared, "--since", strconv.FormatInt(after, 10))
	if len(got) != len(all)-1 {
		t.Fatalf("--since %d printed %d events, want %d", after, len(got), len(all)-1)
	}
	for i, ev := range got {
		if ev.Seq <= after || ev.Seq != all[i+1].Seq {
			t.Errorf("--since %d printed seq %d at %d, want %d", after, ev.Seq, i, all[i+1].Seq)
		}
	}
	if got := evcmdRun(t, root, shared, "--since", strconv.FormatInt(all[len(all)-1].Seq, 10)); len(got) != 0 {
		t.Errorf("--since the last seq printed %+v, want nothing", got)
	}
	r := runEnv(t, root, evcmdEnv(shared), "events", "--since", "-1")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "--since") {
		t.Errorf("--since -1: %+v, want exit %d naming --since", r, ExitUsage)
	}
	r = runEnv(t, root, evcmdEnv(shared), "events", "--since", "x")
	if r.code != ExitUsage {
		t.Errorf("--since x: %+v, want exit %d", r, ExitUsage)
	}
}

func TestEventsFiltersByGoalAndTask(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root, goals := evcmdRepo(t, shared, 2)
	g2 := goals[1]
	got := evcmdRun(t, root, shared, "--goal", g2)
	if len(got) < 3 {
		t.Fatalf("--goal %s printed %+v, want its goal and task events", g2, got)
	}
	for _, ev := range got {
		if ev.GoalID != g2 && !strings.HasPrefix(ev.TaskID, g2+"/") {
			t.Errorf("--goal %s printed %+v", g2, ev)
		}
	}
	task := goals[0] + "/a"
	got = evcmdRun(t, root, shared, "--task", task)
	if len(got) == 0 {
		t.Fatalf("--task %s printed nothing", task)
	}
	for _, ev := range got {
		if ev.TaskID != task {
			t.Errorf("--task %s printed %+v", task, ev)
		}
	}
	r := runEnv(t, root, evcmdEnv(shared), "events", "--goal", "g999")
	if r.code != ExitError || !strings.Contains(r.stderr, "mill goal list") {
		t.Errorf("unknown goal: %+v, want exit %d naming mill goal list", r, ExitError)
	}
	r = runEnv(t, root, evcmdEnv(shared), "events", "--task", goals[0]+"/zzz")
	if r.code != ExitError || !strings.Contains(r.stderr, "mill task list") {
		t.Errorf("unknown task: %+v, want exit %d naming mill task list", r, ExitError)
	}
}

func TestEventsListsOnlyTheCurrentRepositoryUnlessAll(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	rootA, goalsA := evcmdRepo(t, shared, 1)
	_, goalsB := evcmdRepo(t, shared, 1)
	goalOf := func(ev evcmdLine) string {
		if ev.GoalID != "" {
			return ev.GoalID
		}
		g, _, _ := strings.Cut(ev.TaskID, "/")
		return g
	}
	seen := map[string]bool{}
	for _, ev := range evcmdRun(t, rootA, shared) {
		seen[goalOf(ev)] = true
	}
	if !seen[goalsA[0]] || seen[goalsB[0]] || len(seen) != 1 {
		t.Errorf("events in repo A saw goals %v, want only %s", seen, goalsA[0])
	}
	seen = map[string]bool{}
	for _, ev := range evcmdRun(t, rootA, shared, "--all") {
		seen[goalOf(ev)] = true
	}
	if !seen[goalsA[0]] || !seen[goalsB[0]] {
		t.Errorf("events --all saw goals %v, want %s and %s", seen, goalsA[0], goalsB[0])
	}
}

func TestEventsFollowPrintsNewEventsUntilCancelled(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root, goals := evcmdRepo(t, shared, 1)
	before := evcmdRun(t, root, shared)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, errb := &syncBuffer{}, &syncBuffer{}
	env := evcmdEnv(shared)
	env.Stdout, env.Stderr, env.Dir = out, errb, root
	done := make(chan int, 1)
	go func() { done <- Run(ctx, env, []string{"events", "--follow"}) }()

	waitLines := func(n int) []evcmdLine {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for {
			s := out.String()
			if strings.Count(s, "\n") >= n {
				return evcmdParse(t, s)
			}
			if time.Now().After(deadline) {
				t.Fatalf("waited for %d lines, got:\n%s\nstderr: %s", n, s, errb.String())
			}
			select {
			case code := <-done:
				t.Fatalf("events --follow exited %d early; stderr: %s", code, errb.String())
			case <-time.After(time.Millisecond):
			}
		}
	}
	waitLines(len(before))

	s := sharedStoreOpen(t, shared, store.Repo{})
	var appended []int64
	for i := 0; i < 2; i++ {
		seq, err := s.AppendEvent(context.Background(), "goal-plan-updated", goals[0], "", nil)
		if err != nil {
			t.Fatal(err)
		}
		appended = append(appended, seq)
		got := waitLines(len(before) + i + 1)
		last := got[len(got)-1]
		if last.Seq != seq || last.Kind != "goal-plan-updated" || last.GoalID != goals[0] {
			t.Errorf("followed event = %+v, want seq %d goal-plan-updated of %s", last, seq, goals[0])
		}
	}
	cancel()
	select {
	case code := <-done:
		if code != ExitOK {
			t.Errorf("events --follow exited %d after cancel, want %d; stderr: %s", code, ExitOK, errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("events --follow did not return after the context was cancelled")
	}
	if got := evcmdParse(t, out.String()); len(got) != len(before)+len(appended) {
		t.Errorf("printed %d events, want %d (no duplicates)", len(got), len(before)+len(appended))
	}
}

func TestEventsWorksWhileTheRunLockIsHeld(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	root, _ := evcmdRepo(t, shared, 1)
	holdScopedRunLock(t, root, runlock.Scope{})
	if got := evcmdRun(t, root, shared); len(got) == 0 {
		t.Error("events printed nothing while the run lock was held")
	}
}
