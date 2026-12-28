package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// handoffRepo is rtpRepo, the publish-blocked task g2/a, with a check_cmd that fails and
// touches the returned marker when it runs.
func handoffRepo(t *testing.T) (root, marker string, s *store.Store) {
	t.Helper()
	root, _, s = rtpRepo(t, `main\ntask\n`)
	marker = filepath.Join(t.TempDir(), "gate-ran")
	cfgPath := project.PathsAt(root).Config
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	gate := "check_cmd = " + strconv.Quote("touch '"+marker+"'; false")
	if err := os.WriteFile(cfgPath, []byte(strings.Replace(string(cfg), `check_cmd = "true"`, gate, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, marker, s
}

// wantHandedOver checks that g2/a is still publish-blocked at head, with a retry request, and
// that no gate ran.
func wantHandedOver(t *testing.T, root, marker string, s *store.Store, head string) {
	t.Helper()
	tk := rpbTask(t, s, "g2/a")
	br, err := s.GetBranch(context.Background(), "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || !tk.Approved || br.HeadSHA != head {
		t.Errorf("g2/a = %s, mark %d, approved %v, head %s (was %s); want it publish-blocked as before", tk.Status, tk.PublishBlocked, tk.Approved, br.HeadSHA, head)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("the gate ran in the caller (%v)", err)
	}
	wantTaskRetryRequest(t, root, "g2/a")
}

func TestTaskRetryOfAPublishBlockedTaskWithoutARunNamesTheRun(t *testing.T) {
	t.Parallel()
	root, marker, s := handoffRepo(t)
	br, err := s.GetBranch(context.Background(), "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "task", "retry", "g2/a")
	want := "Retrying g2/a without a new attempt: it is ready; start (or join with) `mill run g2`, which gates and publishes it."
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("task retry: %+v\nwant stdout %s", r, want)
	}
	wantHandedOver(t, root, marker, s, br.HeadSHA)
}

func TestTaskRetryOfAPublishBlockedTaskHandsItToTheRunningRun(t *testing.T) {
	t.Parallel()
	root, marker, s := handoffRepo(t)
	br, err := s.GetBranch(context.Background(), "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g2"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	r := run(t, root, nil, "task", "retry", "g2/a")
	want := fmt.Sprintf("Retrying g2/a without a new attempt: handed to the running mill run (pid %d), which gates and publishes it.", os.Getpid())
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("task retry: %+v\nwant stdout %s", r, want)
	}
	wantHandedOver(t, root, marker, s, br.HeadSHA)
}

func TestTaskRetryWithARunOfAnotherGoalNamesTheRun(t *testing.T) {
	t.Parallel()
	root, marker, s := handoffRepo(t)
	br, err := s.GetBranch(context.Background(), "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	r := run(t, root, nil, "task", "retry", "g2/a")
	if r.code != ExitOK || !strings.Contains(r.stdout, "start (or join with) `mill run g2`") || strings.Contains(r.stdout, "handed to") {
		t.Fatalf("task retry while a run of g1 holds the lock: %+v; want it to name `mill run g2`", r)
	}
	wantHandedOver(t, root, marker, s, br.HeadSHA)
}

func TestTaskRetryOfABlockedTaskSaysTheRunningRunPicksItUp(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	r := run(t, root, nil, "task", "retry", "g1/a")
	want := fmt.Sprintf("Retrying g1/a: back to pending; the running mill run (pid %d) picks it up.", os.Getpid())
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("task retry: %+v\nwant stdout %s", r, want)
	}
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskPending {
		t.Errorf("g1/a = %s, want pending", st)
	}
	if reqs := retryRequestsOf(t, s); len(reqs) != 0 {
		t.Errorf("retry requests = %+v, want none for a task back to pending", reqs)
	}
}
