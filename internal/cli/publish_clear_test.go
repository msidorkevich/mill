package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// publishClearFail republishes the publish-blocked task solo with a tree builder that fails
// with err, and returns what clears the block afterwards.
func publishClearFail(t *testing.T, err error) store.Task {
	t.Helper()
	root, _, s := rpbSolo(t)
	return republishCauseRetry(t, root, s, func(context.Context, string, string, string, string) (string, []string, error) {
		return "", nil, err
	})
}

// publishClearWant fails the test unless tk records the clear condition want.
func publishClearWant(t *testing.T, tk store.Task, want store.BlockClear) {
	t.Helper()
	if tk.BlockClear == nil || *tk.BlockClear != want {
		t.Errorf("block clear = %+v, want %+v; reason %q", tk.BlockClear, want, tk.Reason)
	}
}

// Serial: replaces the process-wide tree builder (publish.SetTreeBuilder).
func TestPublishClearOfABaseMoveIsBaseMovedAtTheBaseTip(t *testing.T) {
	root, bare, s := rpbSolo(t)
	rpbPushMain(t, root, "other.txt", "o\n")
	tip := strings.TrimSpace(gitC(t, bare, "rev-parse", "main"))
	tk := republishCauseRetry(t, root, s, extraPathBuilder("extra.txt"))
	publishClearWant(t, tk, store.BlockClear{Kind: store.ClearBaseMoved, Ref: tip})
}

func TestPublishClearOfAnUnreachableRemoteIsReachable(t *testing.T) {
	root, _, s := rpbSolo(t)
	// Nothing listens on this port: git ls-remote fails with "Connection refused".
	gitC(t, root, "remote", "set-url", "origin", "git://127.0.0.1:1/none.git")
	tk := publishClearRepublish(t, root, s, "solo")
	publishClearWant(t, tk, store.BlockClear{Kind: store.ClearReachable, Free: true})
}

// publishClearRepublish re-publishes the publish-blocked task id of root with
// republishBlocked, expects it to fail, and returns the task after it.
func publishClearRepublish(t *testing.T, root string, s *store.Store, id string) store.Task {
	t.Helper()
	ctx := context.Background()
	paths, cfg, ps, err := openProject(ctx, Env{Dir: root})
	if err != nil {
		t.Fatal(err)
	}
	defer ps.Close()
	var out, errb strings.Builder
	env := Env{Dir: root, Stdout: &out, Stderr: &errb}
	rv, err := newMoveResolver(env, "run", paths, cfg, ps, env.Stdout)
	if err != nil {
		t.Fatal(err)
	}
	if err := republishBlocked(ctx, env, ps, cfg, paths, store.NewClaimer("run"), rv, rpbTask(t, s, id)); err == nil {
		t.Fatalf("republish of %s succeeded:\n%s%s", id, out.String(), errb.String())
	}
	tk := rpbTask(t, s, id)
	if tk.Status != store.TaskBlocked || tk.PublishBlocked == 0 {
		t.Fatalf("%s = %s, mark %d: %q; want publish-blocked", id, tk.Status, tk.PublishBlocked, tk.Reason)
	}
	return tk
}

// publishClearStacked is a goal g2 whose task g2/a is published to a remote and whose child g2/b
// is publish-blocked. Its status hook answers every query until <dir>/down exists; from then on
// its pr-state query runs down instead.
func publishClearStacked(t *testing.T, down string) (root string, s *store.Store) {
	t.Helper()
	dir := t.TempDir()
	flag := filepath.Join(dir, "down")
	script := `case "$MILL_HOOK_EVENT" in
pr-state) if [ -f '` + flag + `' ]; then . '` + flag + `'; fi
  echo '{"schema":"mill/pr-state@1","number":1,"state":"open","target":"main","url":""}'; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
esac
echo '{"schema":"mill/status@1","state":"pending","url":"","checks":[]}'
`
	root = goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "hook_timeout = \""+runwHookTimeout+"\"\nstatus = '''"+script+"'''\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := run(t, root, nil, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK {
		t.Fatalf("approve parent: %+v", r)
	}
	s = openTestStore(t, root)
	rpbBlock(t, s, "g2/b")
	if err := os.WriteFile(flag, []byte(down), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, s
}

func TestPublishClearOfAnUnreachableStatusHookIsReachable(t *testing.T) {
	t.Parallel()
	// gh's answer when it cannot reach the API names no network failure git or ssh print.
	root, s := publishClearStacked(t, `echo "error connecting to api.github.com" >&2; echo "check your internet connection or https://githubstatus.com" >&2; exit 1`)
	tk := publishClearRepublish(t, root, s, "g2/b")
	if !strings.Contains(tk.Reason, "status hook (pr-state) for branch review/g2/a failed (exit 1)") {
		t.Errorf("reason does not name the failed pr-state query of the parent: %q", tk.Reason)
	}
	publishClearWant(t, tk, store.BlockClear{Kind: store.ClearReachable, Free: true})
}

func TestPublishClearOfAStatusHookWithABadAnswerIsOperator(t *testing.T) {
	t.Parallel()
	root, s := publishClearStacked(t, `echo 'not json'; exit 0`)
	tk := publishClearRepublish(t, root, s, "g2/b")
	if !strings.Contains(tk.Reason, "pr-state") {
		t.Errorf("reason does not name the pr-state query: %q", tk.Reason)
	}
	publishClearWant(t, tk, store.BlockClear{Kind: store.ClearOperator})
}

// Serial: replaces the process-wide tree builder (publish.SetTreeBuilder).
func TestPublishClearOfAnyOtherFailureIsOperator(t *testing.T) {
	tk := publishClearFail(t, errors.New("tree builder broke"))
	publishClearWant(t, tk, store.BlockClear{Kind: store.ClearOperator})
}
