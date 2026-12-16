package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// rpbBlock approves the verified task id and blocks it as a failed publish does.
func rpbBlock(t *testing.T, s *store.Store, id string) {
	t.Helper()
	ctx := context.Background()
	n, err := s.MaxAttemptN(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, id, n); err != nil {
		t.Fatal(err)
	}
	if err := s.BlockPublish(ctx, id, 0, "old publish failure"); err != nil {
		t.Fatal(err)
	}
}

// rpbSolo is a repo with a remote and a publish-blocked standalone task "solo" whose check
// fails when the file "broken" exists.
func rpbSolo(t *testing.T) (root, bare string, s *store.Store) {
	t.Helper()
	root = goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	bare = addRemote(t, root)
	spec := `{"id": "solo", "title": "Solo", "kind": "implement", "spec": "write", "acceptance": ["ok"],
  "checks": ["test ! -f broken"], "owns": [], "depends_on": [], "size": "S"}`
	if r := groupBRun(t, root, "task", "run", "--file", writeFile(t, spec)); r.code != ExitOK {
		t.Fatalf("task run: %+v", r)
	}
	s = openTestStore(t, root)
	rpbBlock(t, s, "solo")
	return root, bare, s
}

// rpbPushMain commits name on main and pushes it.
func rpbPushMain(t *testing.T, root, name, body string) {
	t.Helper()
	commitOnMain(t, root, name, body)
	gitC(t, root, "push", "-q", "origin", "main")
}

// rpbTask returns task id.
func rpbTask(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestTaskRebasePublishesPublishBlockedTask(t *testing.T) {
	t.Parallel()
	for name, move := range map[string]bool{"moved": true, "up to date": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, bare, s := rpbSolo(t)
			if move {
				rpbPushMain(t, root, "other.txt", "o\n")
			}
			r := run(t, root, nil, "task", "rebase", "solo")
			if r.code != ExitOK || !strings.Contains(r.stdout, "solo is published as ") || strings.Contains(r.stdout, "--retry-blocked") {
				t.Fatalf("rebase: %+v", r)
			}
			if tk := rpbTask(t, s, "solo"); tk.Status != store.TaskPublished || tk.PublishBlocked != 0 {
				t.Errorf("solo = %s, mark %d: %s", tk.Status, tk.PublishBlocked, tk.Reason)
			}
			br, err := s.GetBranch(context.Background(), "solo")
			if err != nil {
				t.Fatal(err)
			}
			if got := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef("solo")]; got == "" || got != br.PublishedSHA {
				t.Errorf("remote review ref %q, published %q; refs %v", got, br.PublishedSHA, remoteRefs(t, bare))
			}
			if n := rebaseResolveRoles(t, s, "solo"); n["implementer"] != 1 {
				t.Errorf("attempts by role = %v, want no new implementer", n)
			}
		})
	}
}

func TestTaskRebaseKeepsPublishBlockWhenMoveOrGateFails(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		file string
		args []string
		want string
	}{
		"gate":     {file: "broken", args: []string{"solo"}, want: "publishing the approved task failed"},
		"conflict": {file: "solo.txt", args: []string{"--no-resolve", "solo"}, want: "conflicts"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root, bare, s := rpbSolo(t)
			rpbPushMain(t, root, tc.file, "main\n")
			r := run(t, root, nil, append([]string{"task", "rebase"}, tc.args...)...)
			if r.code != ExitError || strings.Contains(r.stdout, "--retry-blocked") {
				t.Fatalf("rebase: %+v", r)
			}
			tk := rpbTask(t, s, "solo")
			if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 || !strings.Contains(tk.Reason, tc.want) {
				t.Errorf("solo = %s, mark %d: %q", tk.Status, tk.PublishBlocked, tk.Reason)
			}
			for ref := range remoteRefs(t, bare) {
				if ref == "refs/heads/"+publish.ReviewRef("solo") {
					t.Errorf("published %s", ref)
				}
			}
		})
	}
}

func TestTaskRebaseQueuesPublishBlockedTaskBehindDependency(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	s := openTestStore(t, root)
	rpbBlock(t, s, "g2/b")

	r := run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b is verified and approved, queued: publishes when g2/a is published") ||
		strings.Contains(r.stdout, "--retry-blocked") {
		t.Fatalf("rebase: %+v", r)
	}
	if tk := rpbTask(t, s, "g2/b"); tk.Status != store.TaskVerified || !tk.Approved || tk.PublishBlocked != 0 || tk.Reason != "" {
		t.Errorf("g2/b = %s approved %t mark %d: %q", tk.Status, tk.Approved, tk.PublishBlocked, tk.Reason)
	}
}

func TestTaskRebaseKeepsPublishBlockWhenResolutionFails(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {"solo": ` + rebaseResolveSteps(`{"clash.txt": "task\n"}`, `{"clash.txt": "<<<<<<< a\nmain\n=======\ntask\n>>>>>>> b\n"}`) + `}}`
	root := goalRepo(t, script, "")
	spec := `{"id": "solo", "title": "Solo", "kind": "implement", "spec": "write", "acceptance": ["ok"],
  "checks": ["test -f clash.txt"], "owns": [], "depends_on": [], "size": "S"}`
	if r := groupBRun(t, root, "task", "run", "--file", writeFile(t, spec)); r.code != ExitOK {
		t.Fatalf("task run: %+v", r)
	}
	s := openTestStore(t, root)
	rpbBlock(t, s, "solo")
	commitOnMain(t, root, "clash.txt", "main\n")

	r := run(t, root, nil, "task", "rebase", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "solo is blocked: ") {
		t.Fatalf("rebase: %+v", r)
	}
	if tk := rpbTask(t, s, "solo"); tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 ||
		tk.RestackBlockedFrom != "" || !strings.Contains(tk.Reason, "moving onto main") {
		t.Errorf("solo = %s, mark %d, from %q: %q", tk.Status, tk.PublishBlocked, tk.RestackBlockedFrom, tk.Reason)
	}
}
