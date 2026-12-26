package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// TestKeepWatchStartsNoTaskAndSendsFailingCIBack: with a ready pending task in the repository,
// `mill keep --watch` starts no implementer or verifier for it. A published task whose CI fails
// is sent back once, and the watch does not start it either.
func TestKeepWatchStartsNoTaskAndSendsFailingCIBack(t *testing.T) {
	t.Parallel()
	root, _, h := ciE2ESetup(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	old := ciPollPublishedSHA(t, s, ciE2ETask)

	// g2: approved, with one ready pending task the fake script could implement and verify.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve g2: %+v", r)
	}
	script := `{"tasks": {"g1/a": ` + taskSteps(`{"a.txt": "fixed\n"}`) + `, "g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	ciE2EStatus(t, h, "failure", hook.StatusCheck{Name: "unit", State: "failure", URL: "https://example.test/checks/unit", Summary: "FAIL TestA"})

	runCtx, cancel := context.WithTimeout(ctx, testenv.HangLimit(t))
	defer cancel()
	// The passes queue the CI fixer and a worker of its own sends the task back, so the watch
	// is interrupted only once the task is sent back (it is, by a pass that follows) and at
	// least 3 passes ran: further passes prove the watch starts nothing.
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		tk, err := s.GetTask(ctx, ciE2ETask)
		if err != nil && ctx.Err() == nil {
			t.Errorf("read %s between passes: %v", ciE2ETask, err)
			cancel()
		}
		if waits >= 3 && err == nil && tk.Status == store.TaskPending && tk.SentBack {
			cancel()
		}
		return rwSleep(ctx)
	}
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, KeepWait: wait, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}
	if code := Run(runCtx, env, []string{"keep", "--watch", "--interval", keepMinInterval.String()}); code != ExitOK {
		t.Fatalf("keep --watch = %d\nstdout:\n%s\nstderr:\n%s", code, &out, &errb)
	}
	if waits < 3 {
		t.Errorf("waits = %d, want at least 3 passes before the interrupt", waits)
	}

	if got := ciPollPublishedSHA(t, s, ciE2ETask); got != old {
		t.Errorf("published head of %s = %s after the watch, want unchanged %s: the watch started a fix\n%s", ciE2ETask, got, old, &out)
	}
	rsbWantSentBack(t, s, ciE2ETask, old, "unit")
	task, err := s.GetTask(ctx, "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != store.TaskPending {
		t.Errorf("g2/a is %s after the watch, want pending: the watch starts no task", task.Status)
	}
	if _, err := os.Stat(filepath.Join(project.PathsAt(root).Root, "w.txt")); err == nil {
		t.Errorf("w.txt exists: the watch ran the implementer of g2/a")
	}
	if br, err := s.GetBranch(ctx, "g2/a"); err == nil && br.HeadSHA != "" {
		t.Errorf("g2/a has a branch %+v: the watch ran its implementer", br)
	}
}
