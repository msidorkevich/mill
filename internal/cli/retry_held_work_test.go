package cli

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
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

func TestRunCommandRunsRetryHeldItems(t *testing.T) {
	t.Parallel()
	var kw scheduler.Commands = &runCommand{}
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
	hookExited := filepath.Join(dir, "hook-exited")
	// The first publish hook says it started, waits for the test to write to the release pipe,
	// then says it is done reading; later ones return at once.
	hook := "mkdir '" + filepath.Join(dir, "first") + "' 2>/dev/null && { touch '" + started + "'; cat '" + release + "'; touch '" + hookExited + "'; }; true"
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
	if err := rhwRelease(release, hookExited, end); err != nil {
		t.Fatal(err)
	}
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
	if q, err := s.CommandQueue(context.Background()); err != nil || len(q) != 0 {
		t.Errorf("keeper work left = %+v, %v; want none", q, err)
	}
	if got := finishedRetryHeld(t, root, "g2/a"); got != (keeperWorkEnd{store.CommandDone, store.TaskPublished}) {
		t.Errorf("retry-held item of g2/a ended %+v, want done with outcome %s", got, store.TaskPublished)
	}
	assertNoClaims(t, root)
}

// rhwReleasePoll is how long rhwRelease waits between two tries to open the release pipe.
// It only paces the retries; whether the hook can still read is decided by the marker and the
// End, never by how long it took.
const rhwReleasePoll = 5 * time.Millisecond

// rhwRelease writes to the FIFO the publish hook reads, and closes it, so the hook can return.
// It opens the FIFO without blocking and tries again while there is no reader yet. It fails
// at once, naming the publish hook, when the hook has exited (hookExited exists) or end.C is
// closed, as nothing can read the FIFO any more.
func rhwRelease(fifo, hookExited string, end testenv.End) error {
	tick := time.NewTicker(rhwReleasePoll)
	defer tick.Stop()
	for {
		f, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err == nil {
			_, werr := f.Write([]byte("release\n"))
			cerr := f.Close()
			if werr != nil {
				return fmt.Errorf("release the publish hook: write %s: %w", fifo, werr)
			}
			if cerr != nil {
				return fmt.Errorf("release the publish hook: close %s: %w", fifo, cerr)
			}
			return nil
		}
		if !errors.Is(err, syscall.ENXIO) {
			return fmt.Errorf("release the publish hook: open %s: %w", fifo, err)
		}
		if _, serr := os.Stat(hookExited); serr == nil {
			return fmt.Errorf("release the publish hook: it exited (%s exists) and no longer reads %s", hookExited, fifo)
		} else if !errors.Is(serr, os.ErrNotExist) {
			return fmt.Errorf("release the publish hook: check %s: %w", hookExited, serr)
		}
		select {
		case <-end.C:
			return fmt.Errorf("release the publish hook: %s, and nothing reads %s any more", end.What, fifo)
		case <-tick.C:
		}
	}
}

func TestRetryHeldWorkReleaseFailsWhenHookIsGone(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		gone func(t *testing.T, hookExited string, end chan struct{})
	}{
		{"hook exited", func(t *testing.T, hookExited string, _ chan struct{}) {
			if err := os.WriteFile(hookExited, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"run ended", func(_ *testing.T, _ string, end chan struct{}) { close(end) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			fifo := filepath.Join(dir, "release")
			if err := syscall.Mkfifo(fifo, 0o600); err != nil {
				t.Fatal(err)
			}
			hookExited := filepath.Join(dir, "hook-exited")
			end := make(chan struct{})
			// Nothing ever opens the FIFO for reading: only the marker or the End stops the
			// release.
			tc.gone(t, hookExited, end)
			errc := make(chan error, 1)
			go func() { errc <- rhwRelease(fifo, hookExited, testenv.End{What: "mill run returned", C: end}) }()
			err := testenv.Receive(t, "the release to return", errc)
			if err == nil {
				t.Fatal("rhwRelease succeeded with no reader, want an error naming the publish hook")
			}
			if !strings.Contains(err.Error(), "publish hook") {
				t.Errorf("rhwRelease error = %q, want it to name the publish hook", err)
			}
		})
	}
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
	rows, err := db.Query(`SELECT status, outcome FROM commands WHERE kind = ? AND task_id = ?`, store.CommandRetryHeld, task)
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
	if _, queued, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandRetryHeld, TaskID: "g2/a", Reason: "retry requested"}, time.Now()); err != nil || !queued {
		t.Fatalf("queue retry-held work: queued %v, %v", queued, err)
	}
	var out bytes.Buffer
	env := Env{Stdout: &out, Stderr: &out}
	w := &runCommand{env: env, who: "keep", s: s, claimer: keeperWorkClaimer("keep"), now: time.Now,
		opts: func() keeper.Options { return keeper.Options{} }}
	ran, err := drainOne(context.Background(), env, s, w, scheduler.NewAgentSlots(1))
	if err != nil || !ran {
		t.Fatalf("drainOne = %v, %v; want the item run\n%s", ran, err, out.String())
	}
	if got := finishedRetryHeld(t, root, "g2/a"); got != (keeperWorkEnd{store.CommandDone, "nothing to do"}) {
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
