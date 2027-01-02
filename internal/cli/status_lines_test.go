package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// cslClaim claims task id for this process, which is alive, and sets its move phase.
func cslClaim(t *testing.T, s *store.Store, id, phase, logDir string) {
	t.Helper()
	ctx := context.Background()
	c := store.NewClaimer("sync")
	if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, id, "moving it"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, id, phase, logDir); err != nil {
		t.Fatal(err)
	}
}

// cslRender renders mill watch with s.
func cslRender(t *testing.T, paths project.Paths, s *store.Store) string {
	t.Helper()
	var b strings.Builder
	if err := renderWatch(context.Background(), &b, paths, config.Default(), s, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestGoalShowAndWatchPrintMovePhaseOfBlockedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := watchRepo(t)
	paths := project.PathsAt(root)
	s := wrdStore(t, root)
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskBlocked, "oldphase", "old block reason"); err != nil {
		t.Fatal(err)
	}
	phase := store.MovePhaseResolving([]string{"a.txt"})
	cslClaim(t, s, "g1/b", phase, "")

	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "blocked (resolving conflicts in a.txt)") {
		t.Fatalf("goal show: %+v", r)
	}
	if strings.Contains(r.stdout, "old block reason") || strings.Contains(r.stdout, "oldphase") {
		t.Errorf("goal show prints the old state: %+v", r)
	}
	out := cslRender(t, paths, s)
	if !strings.Contains(out, "claimed by sync") || !strings.Contains(out, ": "+phase+"  held ") || strings.Contains(out, "moving it") {
		t.Errorf("watch:\n%s", out)
	}
}

func TestWatchPrintsMovePhaseNextToRunningAttempt(t *testing.T) {
	t.Parallel()
	root := watchRepo(t)
	s := wrdStore(t, root)
	storetest.SetStatus(t, s, "g1/b", store.TaskVerified)
	cslClaim(t, s, "g1/b", store.MovePhaseVerifying, "")
	if _, err := s.StartAttempt(context.Background(), "g1/b", 1, "verifier"); err != nil {
		t.Fatal(err)
	}
	out := cslRender(t, project.PathsAt(root), s)
	if !strings.Contains(out, "verifier") || !strings.Contains(out, store.MovePhaseVerifying) || strings.Contains(out, "claimed by") {
		t.Errorf("watch:\n%s", out)
	}
}

func TestWatchPrintsGateLogOfGateAfterRebase(t *testing.T) {
	t.Parallel()
	root := watchRepo(t)
	s := wrdStore(t, root)
	storetest.SetStatus(t, s, "g1/b", store.TaskVerified)
	dir := t.TempDir()
	log := filepath.Join(dir, "gate-0.log")
	if err := os.WriteFile(log, []byte("compiling\nok  pkg 0.3s\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cslClaim(t, s, "g1/b", store.MovePhaseGating, dir)
	out := cslRender(t, project.PathsAt(root), s)
	// The row cuts the step to its width, which a long log path exceeds.
	if want := "gating after rebase: ok  pkg 0.3s (" + log[:min(len(log), 20)]; !strings.Contains(out, want) || !strings.Contains(out, "  held ") {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
}

func TestGoalShowAndWatchHideMovePhaseOfDeadProcess(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := watchRepo(t)
	s := wrdStore(t, root)
	storetest.SetStatus(t, s, "g1/b", store.TaskBlocked)
	// No process has this pid, so the claim is dead.
	c := store.Claimer{Owner: "gone", PID: 1 << 30, Command: "sync"}
	if err := s.ClaimTasks(ctx, c, []string{"g1/b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, "g1/b", store.MovePhaseRepublishing, ""); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || strings.Contains(r.stdout, store.MovePhaseRepublishing) {
		t.Errorf("goal show: %+v", r)
	}
	if out := cslRender(t, project.PathsAt(root), s); strings.Contains(out, store.MovePhaseRepublishing) {
		t.Errorf("watch:\n%s", out)
	}
}

func TestGoalShowAndWatchPrintWaitReasonOfPendingTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := watchRepo(t)
	s := wrdStore(t, root)
	const reason = "waiting for a free agent slot (max_parallel = 2)"
	if err := s.SetWait(ctx, "g1/b", store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2}); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\n\nb: "+reason+"\n") {
		t.Errorf("goal show: %+v", r)
	}
	// Once with something running, once with nothing running.
	paths := project.PathsAt(root)
	want := "\nBlocked, clears by itself (1)\ng1/b  until an agent slot is free (max_parallel = 2)\n"
	if out := cslRender(t, paths, s); !strings.Contains(out, want) {
		t.Errorf("watch lacks %q:\n%s", want, out)
	}
	attempts, err := s.RunningAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range attempts {
		if err := s.FinishAttempt(ctx, a.ID, "failed", a.Usage, false, "", ""); err != nil {
			t.Fatal(err)
		}
	}
	narEndAgents(t, s)
	storetest.SetStatus(t, s, "g1/a", store.TaskFailed)
	if out := cslRender(t, paths, s); !strings.Contains(out, "failed\n\n"+want[1:]) || strings.Contains(out, "nothing running") {
		t.Errorf("idle watch:\n%s", out)
	}
}

func TestGoalShowAndWatchOutputUnchangedWithoutMovePhaseOrWaitReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := watchRepo(t)
	paths := project.PathsAt(root)
	attempts, err := wrdStore(t, root).RunningAttempts(ctx)
	if err != nil || len(attempts) != 1 {
		t.Fatalf("running attempts %+v, %v; want one", attempts, err)
	}
	started := attempts[0].StartedAt
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return started.Add(5 * time.Second) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskBlocked, "checks", "the checks failed"); err != nil {
		t.Fatal(err)
	}
	c := store.NewClaimer("sync")
	if err := s.ClaimTasks(ctx, c, []string{"g1/b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, "g1/b", "moving it"); err != nil {
		t.Fatal(err)
	}
	watch := func(want string) {
		t.Helper()
		var b strings.Builder
		if err := renderWatch(ctx, &b, paths, config.Default(), s, "", started.Add(65*time.Second)); err != nil {
			t.Fatal(err)
		}
		if got := b.String(); got != want {
			t.Errorf("watch:\n%q\nwant:\n%q", got, want)
		}
	}

	r := run(t, root, nil, "goal", "show", "g1")
	wantShow := `g1: goal
  status    running
  reason    g1/b blocked
  spend     1,234 tokens (billable), $0.50

ID  STATUS               DEPENDS ON  ATTEMPTS  TOKENS  COST
a   running (implement)              2         1,234   0.50
b   blocked (checks)                 0         0       0.00
`
	if r.code != ExitOK || r.stdout != wantShow {
		t.Errorf("goal show: exit %d\n%q\nwant:\n%q", r.code, r.stdout, wantShow)
	}
	watch(`all tasks: 1 running, 1 blocked

Running (2)
g1/a  implement #2  running 1m05s
` + fmt.Sprintf("g1/b  claimed by %s (pid %d): moving it  held 1m00s\n", c.Command, c.PID) +
		`Needs you (1)
g1/b  blocked, the operator: the checks failed; something runs on it now: act when that ends

TASK  ATTEMPT  ROLE       ELAPSED  TOKENS  COST    LATEST ACTION
g1/a  #2       implement  1m05s    1,234   ~$0.50  Bash go test ./...
`)

	// Nothing running, with a pending task that has no waiting reason; the blocked task waits.
	if err := s.ReleaseClaims(ctx, c, []string{"g1/b"}); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, attempts[0].ID, "failed", attempts[0].Usage, false, "", ""); err != nil {
		t.Fatal(err)
	}
	narEndAgents(t, s)
	storetest.SetStatus(t, s, "g1/a", store.TaskPending)
	watch("all tasks: 1 pending, 1 blocked\n\nNeeds you (1)\ng1/b  blocked: the checks failed; resolve it, then run: mill task retry g1/b\n")
}

// The resolver of a move is queued and started before its attempt is recorded; until then
// only the line of its command stands for the task.
func TestWatchShowsMovePhaseBeforeTheAttemptOfAnAgentCommandIsRecorded(t *testing.T) {
	t.Parallel()
	phase := store.MovePhaseResolving([]string{"a.go"})
	for name, queue := range map[string]func(t *testing.T, s *store.Store){
		"queued":  func(t *testing.T, s *store.Store) { narQueueAgent(t, s, "g1/b", "resolver", 1, time.Now()) },
		"running": func(t *testing.T, s *store.Store) { narAgent(t, s, "g1/b", "resolver", 1, time.Now()) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := watchRepo(t)
			s := openTestStore(t, root)
			cslClaim(t, s, "g1/b", phase, "")
			queue(t, s)
			out := cslRender(t, project.PathsAt(root), s)
			if l := wexLine(out, "g1/b  resolver #1  "+name+" "); !strings.HasSuffix(l, "  now: "+phase) {
				t.Errorf("resolver row = %q, want it to end in the move phase:\n%s", l, out)
			}
		})
	}
}
