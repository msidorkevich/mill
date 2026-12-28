package cli

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestRunKeeperWorkRunsRetryHeldItems(t *testing.T) {
	t.Parallel()
	var kw scheduler.KeeperWork = &runKeeperWork{}
	if r, ok := kw.(scheduler.RetryHeldRunner); !ok || !r.RunsRetryHeld() {
		t.Fatalf("the run's keeper work does not run retry-held items: %T", kw)
	}
}

func TestRetryHeldWorkPublishesWhilePendingTaskStarts(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	if err := syscall.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	started := filepath.Join(dir, "hook-started")
	// The first publish hook says it started, then waits for the test to write to the release
	// pipe; later ones return at once.
	hook := "mkdir '" + filepath.Join(dir, "first") + "' 2>/dev/null && { touch '" + started + "'; cat '" + release + "'; }; true"
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `}}`
	root := goalRepo(t, script, "on_publish = \""+hook+"\"\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if r := run(t, root, nil, "goal", "add-task", "g2", "--file", addTaskCLIFile(t, "b", `[]`, `["b.txt"]`)); r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	addRemote(t, root)
	s := openTestStore(t, root)
	rpbBlock(t, s, "g2/a")

	done, end := swuGo("mill run returned", func() result { return groupBRun(t, root, "run", "g2", "--retry-blocked") })
	testenv.EventuallyUntil(t, "the publish hook of g2/a to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, end)
	// The publish cannot finish before the release: g2/b must start meanwhile.
	testenv.EventuallyUntil(t, "g2/b to start while g2/a is being published", func() bool {
		st, _ := statusOf(t, s, "g2/b")
		return st != store.TaskPending
	}, end)
	f, err := os.OpenFile(release, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	r := testenv.Receive(t, "the run to end", done)
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskPublished {
		t.Errorf("g2/a = %s, want published\n%s%s", st, r.stdout, r.stderr)
	}
	if r.code != ExitOK {
		t.Errorf("run exit %d, want %d: the goal ends with the status its tasks have\n%s%s", r.code, ExitOK, r.stdout, r.stderr)
	}
	if !strings.Contains(r.stdout, "g2/a: keeper retry-held started") || !strings.Contains(r.stdout, "g2/a: keeper retry-held done") ||
		!strings.Contains(r.stdout, "g2/a: published; retried without a new attempt") {
		t.Errorf("g2/a was not published by retry-held keeper work:\n%s%s", r.stdout, r.stderr)
	}
	if q, err := s.KeeperWorkQueue(context.Background()); err != nil || len(q) != 0 {
		t.Errorf("keeper work left = %+v, %v; want none", q, err)
	}
	if got := finishedRetryHeld(t, root, "g2/a"); got != (keeperWorkEnd{store.KeeperWorkDone, store.TaskPublished}) {
		t.Errorf("retry-held item of g2/a ended %+v, want done with outcome %s", got, store.TaskPublished)
	}
	assertNoClaims(t, root)
}

// keeperWorkEnd is the state and outcome a keeper work item ended with.
type keeperWorkEnd struct{ state, outcome string }

// finishedRetryHeld reads how the one retry-held keeper work item of task ended, from the
// project database at root.
func finishedRetryHeld(t *testing.T, root, task string) keeperWorkEnd {
	t.Helper()
	db, err := sql.Open("sqlite", project.PathsAt(root).DB)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT state, outcome FROM keeper_work WHERE kind = ? AND task_id = ?`, store.KeeperWorkRetryHeld, task)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ends []keeperWorkEnd
	for rows.Next() {
		var e keeperWorkEnd
		if err := rows.Scan(&e.state, &e.outcome); err != nil {
			t.Fatal(err)
		}
		ends = append(ends, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(ends) != 1 {
		t.Fatalf("retry-held items of %s = %+v, want one", task, ends)
	}
	return ends[0]
}

func TestRetryHeldWorkWithoutApprovalHasNothingToDo(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `}}`
	root := goalRepo(t, script, "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	// g2/a is verified, not blocked: a retry has nothing to move or publish.
	if _, queued, err := s.QueueKeeperWork(context.Background(), store.KeeperWorkRetryHeld, "g2/a", "retry requested", time.Now()); err != nil || !queued {
		t.Fatalf("queue retry-held work: queued %v, %v", queued, err)
	}
	var out bytes.Buffer
	env := Env{Stdout: &out, Stderr: &out}
	w := &runKeeperWork{env: env, who: "keep", s: s, claimer: keeperWorkClaimer("keep"), now: time.Now,
		opts: func() keeper.Options { return keeper.Options{} }}
	ran, err := drainOne(context.Background(), env, s, w, scheduler.NewAgentSlots(1))
	if err != nil || !ran {
		t.Fatalf("drainOne = %v, %v; want the item run\n%s", ran, err, out.String())
	}
	if got := finishedRetryHeld(t, root, "g2/a"); got != (keeperWorkEnd{store.KeeperWorkDone, "nothing to do"}) {
		t.Errorf("retry-held item of g2/a ended %+v, want done with outcome nothing to do\n%s", got, out.String())
	}
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskVerified {
		t.Errorf("g2/a = %s, want it left verified", st)
	}
	if !strings.Contains(out.String(), "g2/a: retry: nothing to do") {
		t.Errorf("output = %q, want it to say nothing to do", out.String())
	}
	assertNoClaims(t, root)
}
