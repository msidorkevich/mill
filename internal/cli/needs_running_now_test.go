package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// nrnGate gives task id of root a running gate command held by this live process.
func nrnGate(t *testing.T, root, id string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	if _, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: id}, time.Now()); err != nil || !queued {
		t.Fatalf("queue the gate of %s: %v, %v", id, queued, err)
	}
	if c, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), time.Now()); err != nil || !ok || c.TaskID != id {
		t.Fatalf("claim the gate of %s = %+v, %v, %v", id, c, ok, err)
	}
}

func TestNeedsShowsRunningNow(t *testing.T) {
	t.Parallel()
	root := watchRepo(t) // g1/a has a running implement attempt
	jsonBefore := run(t, root, nil, "needs", "--json")
	nrnGate(t, root, "g1/b")

	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	items, section, ok := strings.Cut(r.stdout, "\n\nRunning now:\n")
	if !ok {
		t.Fatalf("needs lacks a Running now section after a blank line:\n%s", r.stdout)
	}
	if strings.Contains(items, "gate g1/b") {
		t.Errorf("the items list the gate row:\n%s", r.stdout)
	}
	lines := strings.Split(strings.TrimSuffix(section, "\n"), "\n")
	if len(lines) != 3 || lines[0] != "  Running (2)" || !strings.HasPrefix(lines[1], "  g1/a  implement #2  running ") ||
		!strings.HasPrefix(lines[2], "  gate g1/b  running ") {
		t.Errorf("Running now rows = %q, want the header, the older agent of g1/a, then the gate of g1/b:\n%s", lines, r.stdout)
	}
	if strings.Contains(section, "holder") {
		t.Errorf("the gate this process holds names its holder:\n%s", r.stdout)
	}

	j := run(t, root, nil, "needs", "--json")
	if j.code != ExitOK || j.stdout != jsonBefore.stdout || strings.Contains(j.stdout, "Running now") {
		t.Errorf("needs --json changed with running rows:\nbefore %s\nafter %+v", jsonBefore.stdout, j)
	}
}

func TestWatchAndNeedsPrintQueuedAgentRow(t *testing.T) {
	t.Parallel()
	root := watchRepo(t) // g1/a has a running implement attempt
	s := openTestStore(t, root)
	id := narQueueAgent(t, s, "g1/b", "implementer", 1, time.Now())
	if err := s.SetQueuedWait(context.Background(), id, "the budget of the goal is spent"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"watch", "--once"}, {"watch", "g1/b", "--once"}, {"needs"}} {
		r := run(t, root, nil, args...)
		var row string
		for _, l := range strings.Split(r.stdout, "\n") {
			if l = strings.TrimPrefix(l, "  "); strings.HasPrefix(l, "g1/b  implementer #1  queued ") {
				row = l
			}
		}
		if r.code != ExitOK || !strings.HasSuffix(row, "  waits: the budget of the goal is spent") {
			t.Errorf("%v lacks the queued agent row of g1/b: %+v", args, r)
		}
	}
}

func TestNeedsPrintsNoRunningNowSectionWhenNothingRuns(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || r.stdout != "Nothing needs you.\n" {
		t.Errorf("needs = %+v, want only Nothing needs you.", r)
	}
}

// nrnWaitLines are the lines of out that start with the id of a task of g1 and the headers of
// the groups of waits, without indent.
func nrnWaitLines(out string) string {
	var ls []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimPrefix(l, "  "); strings.HasPrefix(l, "g1/") ||
			strings.HasPrefix(l, "Blocked, clears by itself (") || strings.HasPrefix(l, "Needs you (") {
			ls = append(ls, l)
		}
	}
	return strings.Join(ls, "\n")
}

func TestRunningNowWaitRowsAreTheSameInWatchNeedsAndDashboard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := wexRepo(t)
	s := openTestStore(t, root)
	base := time.Now()

	// a waits for a gate nobody queued, b for a CI run nobody started, c for an agent slot and
	// the approved d for e.
	wexGated(t, s, "g1/a", "ha", "")
	wexGated(t, s, "g1/b", "hb", "abcdef0123")
	if err := s.RecordTaskPublished(ctx, "g1", "g1/b", store.TaskPublishedData{SHA: "abcdef0123", Ref: "review/g1/b"}); err != nil {
		t.Fatal(err)
	}
	for id, w := range map[string]store.Wait{
		"g1/a": {Kind: store.WaitCommand, For: store.CommandGate, Head: "ha"},
		"g1/c": {Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2},
	} {
		if err := s.SetWait(ctx, id, w); err != nil {
			t.Fatal(err)
		}
	}
	storetest.SetStatus(t, s, "g1/d", store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/d", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RecordApprovalWait(ctx, "g1/d", 1, store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g1/e"}}); err != nil {
		t.Fatal(err)
	}

	gate := "g1/a  waits for a re-gate, but no gate is queued"
	ci := "g1/b  waits for the CI of abcdef01, but no run started since its push"
	clears := "Blocked, clears by itself (2)\ng1/c  until an agent slot is free (max_parallel = 2)\ng1/d  until g1/e is published"
	for _, c := range []struct {
		name  string
		after time.Duration
		want  string
	}{
		{"within the CI start grace", 0, clears + "\nNeeds you (1)\n" + gate},
		{"past the CI start grace", 2 * time.Hour, clears + "\nNeeds you (2)\n" + gate + "\n" + ci},
	} {
		env := Env{Now: func() time.Time { return base.Add(c.after) }}
		w := runEnv(t, root, env, "watch", "--once")
		if got := nrnWaitLines(w.stdout); w.code != ExitOK || got != c.want {
			t.Errorf("%s: watch = %+v\nrows:\n%s\nwant:\n%s", c.name, w, got, c.want)
		}
		n := runEnv(t, root, env, "needs")
		_, section, _ := strings.Cut(n.stdout, "\nRunning now:\n")
		if got := nrnWaitLines(section); n.code != ExitOK || got != c.want {
			t.Errorf("%s: needs = %+v\nrows:\n%s\nwant:\n%s", c.name, n, got, c.want)
		}
		rows, err := tuiRunning(env, s, root, config.Default())(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, r := range rows {
			lines = append(lines, nowrun.Line(r, env.now()))
		}
		if got := strings.Join(lines, "\n"); got != c.want {
			t.Errorf("%s: dashboard rows:\n%s\nwant:\n%s", c.name, got, c.want)
		}
	}
}

// nrnCommit commits everything in root with msg, also when nothing changed, and returns its sha.
func nrnCommit(t *testing.T, root, msg string) string {
	t.Helper()
	ctx := context.Background()
	for _, args := range [][]string{{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "--allow-empty", "-m", msg}} {
		if _, err := gitx.Run(ctx, root, args...); err != nil {
			t.Fatal(err)
		}
	}
	sha, err := gitx.RevParse(ctx, root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestRunningNowComparesTreesInTheRepositoryOfTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := wexRepo(t)
	s := openTestStore(t, root)
	if _, err := s.AssignRepo(ctx, store.Repo{Root: root}); err != nil {
		t.Fatal(err)
	}
	published := nrnCommit(t, root, "published")
	restacked := nrnCommit(t, root, "same tree")
	if err := os.WriteFile(filepath.Join(root, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	changed := nrnCommit(t, root, "another tree")

	other := gitRepo(t)
	for _, from := range []string{root, other, ""} {
		same := waitOptions(s, from, config.Default(), time.Now).SameTree
		if ok, err := same(ctx, published, restacked); err != nil || !ok {
			t.Errorf("from %q: commits with the same tree: %v, %v; want true", from, ok, err)
		}
		if ok, err := same(ctx, published, changed); err != nil || ok {
			t.Errorf("from %q: commits with different trees: %v, %v; want false", from, ok, err)
		}
		if _, err := same(ctx, published, strings.Repeat("1", 40)); err == nil || !strings.Contains(err.Error(), "fetch the commit") {
			t.Errorf("from %q: unknown commit: %v, want an error that says to fetch it", from, err)
		}
	}
	gone := filepath.Join(t.TempDir(), "gone")
	same := waitOptions(s, gone, config.Default(), time.Now).SameTree
	if ok, err := same(ctx, published, strings.Repeat("1", 40)); err != nil || !ok {
		t.Errorf("commit of a repository that is gone: %v, %v; want true, which shows no wait as dead", ok, err)
	}
}
