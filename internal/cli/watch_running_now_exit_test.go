package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// wexRepo has goal g1 with tasks a to e, all pending, in a temporary repository initialised by
// mill.
func wexRepo(t *testing.T) string {
	t.Helper()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	ctx := context.Background()
	s := openTestStore(t, root)
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(id string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "do it", Acceptance: []string{"done"},
			Checks: []string{}, Owns: []string{}, Size: "S", DependsOn: []string{}}
	}
	pl := plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{spec("a"), spec("b"), spec("c"), spec("d"), spec("e")}}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	return root
}

// wexLine returns the line of out that starts with prefix, or "".
func wexLine(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

// wexGated publishes task id at sha ("" for no recorded commit), with a branch at head that
// passed its gate there.
func wexGated(t *testing.T, s *store.Store, id, head, sha string) {
	t.Helper()
	if err := s.SaveBranch(context.Background(), store.Branch{TaskID: id, Name: "mill/" + id, HeadSHA: head, GateSHA: head, PublishedSHA: sha}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id, store.TaskPublished)
}

func TestWatchListsEverythingRunning(t *testing.T) {
	t.Parallel()
	root := wexRepo(t)
	s := openTestStore(t, root)
	ctx := context.Background()
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	// A running gate of g1/a, claimed and started by this process.
	running, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/a", Key: "gate g1/a first"}, at)
	if err != nil || !queued {
		t.Fatalf("queue the running gate: %d, %v, %v", running, queued, err)
	}
	if c, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), at); err != nil || !ok || c.ID != running {
		t.Fatalf("claim the running gate = %+v, %v, %v; want command %d", c, ok, err, running)
	}
	// A queued gate of g1/a, which waits because its task runs the gate above.
	if _, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/a"}, at); err != nil || !queued {
		t.Fatalf("queue the waiting gate: %v, %v", queued, err)
	}
	// A started implement attempt of g1/b.
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "g1/b", 2, "implement"); err != nil {
		t.Fatal(err)
	}
	narAgent(t, s, "g1/b", "implement", 2, at)
	// A claim on g1/c held under `mill task rebase`, resolving conflicts in a.go. The claimer
	// is this live process; only its command is set to the one the claim shows.
	rebase := store.NewClaimer("task")
	rebase.Command = "task rebase"
	if err := s.ClaimTasks(ctx, rebase, []string{"g1/c"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, "g1/c", store.MovePhaseResolving([]string{"a.go"}), ""); err != nil {
		t.Fatal(err)
	}
	// A published task of g1/d that waits for a combined check.
	wexGated(t, s, "g1/d", "hd", "")
	wexGated(t, s, "g1/e", "he", "")
	if err := s.SetWait(ctx, "g1/d", store.Wait{Kind: store.WaitCombined, Tasks: []string{"g1/e"}, Head: "hd", Base: "base1", Detail: "a.go"}); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "watch", "--once", "--interval", groupBWatchInterval)
	if r.code != ExitOK {
		t.Fatalf("watch --once: %+v", r)
	}
	out := r.stdout

	if wexLine(out, "gate g1/a  running ") == "" {
		t.Errorf("watch lacks the running gate row of g1/a:\n%s", out)
	}
	waits := fmt.Sprintf("  waits: its task runs another command (gate %d)", running)
	if l := wexLine(out, "gate g1/a  queued "); !strings.HasSuffix(l, waits) {
		t.Errorf("queued gate row of g1/a = %q, want it to end in %q:\n%s", l, waits, out)
	}
	if wexLine(out, "g1/b  implement #2  running ") == "" {
		t.Errorf("watch lacks the agent row of g1/b with role implement:\n%s", out)
	}
	if wexLine(out, "g1/c  claimed by task rebase (pid ") == "" || !strings.Contains(out, "resolving conflicts in a.go") {
		t.Errorf("watch lacks the rebase claim of g1/c resolving conflicts in a.go:\n%s", out)
	}
	if wexLine(out, "g1/d  until a combined check with g1/e passes (both change a.go)") == "" {
		t.Errorf("watch lacks the waiting task g1/d naming g1/e:\n%s", out)
	}
	if !strings.Contains(out, "\nRunning (3)\n") || !strings.Contains(out, "\nBlocked, clears by itself (2)\n") {
		t.Errorf("watch lacks the headers of 3 running and 2 blocked rows:\n%s", out)
	}

	// Narrowed to a task, the headers count its rows only and a group without any has no header.
	r = run(t, root, nil, "watch", "g1/a", "--once")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nRunning (1)\ngate g1/a  running ") ||
		!strings.Contains(r.stdout, "\nBlocked, clears by itself (1)\ngate g1/a  queued ") {
		t.Errorf("watch g1/a = %+v, want one running and one blocked row under their headers", r)
	}
	r = run(t, root, nil, "watch", "g1/d", "--once")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nBlocked, clears by itself (1)\ng1/d  until ") || strings.Contains(r.stdout, "Running (") {
		t.Errorf("watch g1/d = %+v, want its wait under its header and no Running header", r)
	}

	// The table lists g1/c once it runs an agent, so its claim has no row and is not counted.
	if _, err := s.StartAttempt(ctx, "g1/c", 1, "implement"); err != nil {
		t.Fatal(err)
	}
	narAgent(t, s, "g1/c", "implement", 1, at)
	r = run(t, root, nil, "watch", "g1/c", "--once")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nRunning (1)\ng1/c  implement #1  running ") || strings.Contains(r.stdout, "claimed by") {
		t.Errorf("watch g1/c = %+v, want only its agent counted under Running", r)
	}
}
