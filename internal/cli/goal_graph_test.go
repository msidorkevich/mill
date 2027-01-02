package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

const diamondPlan = `{
  "goal": "Diamond",
  "tasks": [
    {"id": "d", "title": "D", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["d.go"], "depends_on": ["b", "c"], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["b.go"], "depends_on": ["a"], "size": "S"},
    {"id": "c", "title": "C", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["c.go"], "depends_on": ["a"], "size": "S"},
    {"id": "a", "title": "A", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["a.go"], "depends_on": [], "size": "S"}
  ]
}`

func diamondGoal(t *testing.T) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, diamondPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	setStatus(t, root, "g1/a", store.TaskLanded)
	setStatus(t, root, "g1/b", store.TaskVerified)
	setStatus(t, root, "g1/c", store.TaskRunning)
	return root
}

func TestGoalGraphDrawsTaskTree(t *testing.T) {
	t.Parallel()
	root := diamondGoal(t)
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	want := `✔ a      landed
├─ ◆ b   verified
├─ ● c   running
└─▶ ○ d  pending  ⇐ joins b, c
4 tasks: 1 landed, 1 verified, 1 running, 1 pending
`
	if r.stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", r.stdout, want)
	}
}

func TestGoalGraphColorForcedShowsStatusColours(t *testing.T) {
	t.Parallel()
	root := diamondGoal(t)
	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil)}, "goal", "graph", "--color", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	for _, want := range []string{"\x1b[32m✔\x1b[0m", "\x1b[32mlanded\x1b[0m", "\x1b[33m●\x1b[0m", "\x1b[33mrunning\x1b[0m",
		"◆", "○", "⇐ joins b, c", "4 tasks: 1 landed, 1 verified, 1 running, 1 pending"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%q", want, r.stdout)
		}
	}
}

func TestGoalGraphNoColorEnvDisablesColour(t *testing.T) {
	t.Parallel()
	root := diamondGoal(t)
	r := runEnv(t, root, Env{Getenv: fakeGetenv(map[string]string{"NO_COLOR": "1"})}, "goal", "graph", "--color", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	if strings.Contains(r.stdout, "\x1b") || !strings.Contains(r.stdout, "✔ a") {
		t.Errorf("NO_COLOR with --color: %q", r.stdout)
	}
}

const goalGraphFanInPlan = `{
  "goal": "Fan-in",
  "tasks": [
    {"id": "restack-engine", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["a.go"], "depends_on": [], "size": "S"},
    {"id": "sync-uses-engine", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["b.go"], "depends_on": ["restack-engine"], "size": "S"},
    {"id": "keep-uses-engine", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["c.go"], "depends_on": ["sync-uses-engine"], "size": "S"},
    {"id": "rebase-reprepare-resolve", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["d.go"], "depends_on": ["restack-engine"], "size": "S"},
    {"id": "restack-resolve-e2e", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["e.go"], "depends_on": ["keep-uses-engine", "rebase-reprepare-resolve", "restack-engine"], "size": "S"},
    {"id": "readme-resolve-path", "title": "x", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["f.go"], "depends_on": ["keep-uses-engine", "rebase-reprepare-resolve"], "size": "S"}
  ]
}`

func TestGoalGraphFanInShowsWaitsFor(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, goalGraphFanInPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	setStatus(t, root, "g1/restack-engine", store.TaskLanded)
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	for _, want := range []string{
		"│     ├─ ○ restack-resolve-e2e  pending  + waits for rebase-reprepare-resolve\n",
		"│     └─ ○ readme-resolve-path  pending  + waits for rebase-reprepare-resolve\n",
		"6 tasks: 1 landed, 5 pending\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "\x1b") {
		t.Errorf("escape in output to a non-terminal: %q", r.stdout)
	}
}

func TestGoalGraphMermaidPrintsFlowchart(t *testing.T) {
	t.Parallel()
	root := diamondGoal(t)
	r := run(t, root, nil, "goal", "graph", "--mermaid", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	want := `flowchart TD
  a["a<br/>landed"]
  b["b<br/>verified"]
  c["c<br/>running"]
  d["d<br/>pending"]
  a --> b
  a --> c
  b --> d
  c --> d
  classDef landed fill:#2da44e,stroke:#1a7f37,color:#ffffff
  classDef verified fill:#1b998b,stroke:#137a6f,color:#ffffff
  classDef running fill:#f2cc60,stroke:#bf8700,color:#000000
  classDef pending fill:#d0d7de,stroke:#8c959f,color:#000000
  class a landed
  class b verified
  class c running
  class d pending
`
	if r.stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", r.stdout, want)
	}
}

func TestGoalGraphUnknownGoalExitsOne(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	r := run(t, root, nil, "goal", "graph", "g9")
	if r.code != ExitError || !strings.Contains(r.stderr, "mill goal graph") {
		t.Errorf("unknown goal: %+v", r)
	}
	if u := run(t, root, nil, "goal", "graph"); u.code != ExitUsage {
		t.Errorf("missing goal: %+v", u)
	}
}

func TestGoalGraphDraftGoalHasNoTasks(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, diamondPlan))
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "no tasks yet") || !strings.Contains(r.stdout, "mill plan approve g1") {
		t.Errorf("draft: %+v", r)
	}
}

// phaseGoal is the diamond goal with b running in phase gate and c in phase implement.
func phaseGoal(t *testing.T) string {
	t.Helper()
	root := diamondGoal(t)
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseGate, "test"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g1/c", store.TaskRunning, store.PhaseImplement, "test"); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestGoalGraphShowsRunningPhase(t *testing.T) {
	t.Parallel()
	root := phaseGoal(t)
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	want := `✔ a      landed
├─ ◐ b   running (gate)
├─ ● c   running (implement)
└─▶ ○ d  pending  ⇐ joins b, c
4 tasks: 1 landed, 2 running, 1 pending
`
	if r.stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", r.stdout, want)
	}
}

func TestGoalGraphColorForcedColoursPhasesApart(t *testing.T) {
	t.Parallel()
	root := phaseGoal(t)
	r := runEnv(t, root, Env{Getenv: fakeGetenv(nil)}, "goal", "graph", "--color", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	for _, want := range []string{"\x1b[36m◐\x1b[0m", "\x1b[36mrunning (gate)\x1b[0m",
		"\x1b[33m●\x1b[0m", "\x1b[33mrunning (implement)\x1b[0m"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%q", want, r.stdout)
		}
	}
}

// prGraphRepo is a goal with a mergeable, a published and a pending task, where each of the
// first two has recorded the PR URL given for it ("" records none).
func prGraphRepo(t *testing.T, mergeableURL, publishedURL string) string {
	t.Helper()
	root, s := cpsStoreRepo(t, store.TaskMergeable, store.TaskPublished, store.TaskPending)
	ctx := context.Background()
	for id, u := range map[string]string{"g1/a": mergeableURL, "g1/b": publishedURL} {
		if u == "" {
			continue
		}
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", BaseSHA: "abc"}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordHookRun(ctx, "g1", id, store.HookRunData{Event: hook.EventPublish, Command: "open-pr", OutputTail: u}); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestGoalGraphShowsPRNumbersOfMergeableAndPublishedTasks(t *testing.T) {
	t.Parallel()
	root := prGraphRepo(t, "https://github.com/o/r/pull/1650", "https://github.com/o/r/pull/7")
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	want := `◈ a  mergeable #1650
◆ b  published #7
○ c  pending
3 tasks: 1 mergeable, 1 published, 1 pending
`
	if r.stdout != want {
		t.Errorf("got:\n%s\nwant:\n%s", r.stdout, want)
	}
}

func TestGoalGraphShowsPlainStatusWithoutPRNumber(t *testing.T) {
	t.Parallel()
	root := prGraphRepo(t, "", "https://github.com/o/r/pull/7/files")
	r := run(t, root, nil, "goal", "graph", "g1")
	if r.code != ExitOK {
		t.Fatalf("graph: %+v", r)
	}
	if strings.Contains(r.stdout, "#") || !strings.Contains(r.stdout, "mergeable\n") || !strings.Contains(r.stdout, "published\n") {
		t.Errorf("want plain statuses:\n%s", r.stdout)
	}
}
