//go:build e2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// publishOnceFakes are the fakes the test watches: the publish hook's log and the fake remote
// and CI logs, which the remote's post-receive hook appends to.
type publishOnceFakes struct {
	hookLog string // "<event> <task_id> <base_branch>" per on_publish run
	pushLog string // "<ref>" per ref update the remote received
	ciLog   string // "<ref> <sha>" per CI run the remote started (one per review branch update)
}

// publishOnceRepo makes a repo with publish = "auto", a bare remote and goal g1: a, and b
// depending on a. The publish hook and the remote's post-receive hook log into the returned
// fakes.
func publishOnceRepo(t *testing.T, g *gates) (root, bare string, f publishOnceFakes) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}), "")
	dir := t.TempDir()
	f = publishOnceFakes{hookLog: filepath.Join(dir, "hooks.log"), pushLog: filepath.Join(dir, "push.log"), ciLog: filepath.Join(dir, "ci.log")}
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `publish = "manual"`, `publish = "auto"`, 1)
	hookScript := `d=$(cat); f() { printf '%s' "$d" | sed -n "s/.*\"$1\":\"\([^\"]*\)\".*/\1/p"; }; ` +
		`echo "$(f event) $(f task_id) $(f base_branch)" >> '` + f.hookLog + `'`
	top := "on_publish = '''" + hookScript + "'''\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(cfgPath, append([]byte(top), cfg...), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, g, "Parent and child",
		schedTask{id: "a", file: "a.txt"},
		schedTask{id: "b", file: "b.txt", deps: []string{"a"}}))
	bare = addRemote(t, root)
	testenv.WriteExecutable(t, filepath.Join(bare, "hooks", "post-receive"), []byte(
		`while read old new ref; do echo "$ref" >> '`+f.pushLog+`'; `+
			`case "$ref" in refs/heads/review/*) echo "$ref $new" >> '`+f.ciLog+`';; esac; done`+"\n"))
	return root, bare, f
}

// publishOnceLines is the lines of the log file at path that contain want.
func publishOnceLines(t *testing.T, path, want string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []string
	for _, l := range strings.Split(string(raw), "\n") {
		if strings.Contains(l, want) {
			out = append(out, l)
		}
	}
	return out
}

func TestRunPublishesQueuedChildOnceAfterParentLands(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, f := publishOnceRepo(t, g)
	s := openTestStore(t, root)
	r := rmrStartArgs(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, "run", "g1")

	// While a's PR is open, b is queued: not pushed, no publish hook, shown as waiting.
	waitStatus(t, s, r, "g1/a", store.TaskPublished)
	testenv.Eventually(t, "g1/b to be queued waiting for g1/a to land", func() bool {
		return strings.Contains(r.stdout.String(), "queued g1/b; publishes when g1/a")
	})
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/b"]; ok {
		t.Error("the remote has a review branch for g1/b while g1/a is open")
	}
	if got := publishOnceLines(t, f.hookLog, "g1/b"); len(got) != 0 {
		t.Errorf("the publish hook ran for g1/b while g1/a is open: %q", got)
	}
	if st, _ := statusOf(t, s, "g1/b"); st != store.TaskVerified {
		t.Errorf("g1/b = %s while g1/a is open, want verified and queued", st)
	}
	show := run(t, root, nil, "goal", "show", "g1")
	if show.code != ExitOK || !strings.Contains(show.stdout, "publishes when g1/a lands") {
		t.Errorf("goal show does not list g1/b as waiting for g1/a to land: %+v", show)
	}

	// The forge merges a: the run lands a and publishes b onto main.
	mergeReview(t, forge(t, bare), "g1/a")
	waitStatus(t, s, r, "g1/a", store.TaskLanded)
	waitStatus(t, s, r, "g1/b", store.TaskPublished)

	testenv.Eventually(t, "the publish hook to run for g1/b", func() bool {
		return len(publishOnceLines(t, f.hookLog, "publish g1/b")) > 0
	})
	if got := publishOnceLines(t, f.hookLog, "publish g1/b"); len(got) != 1 || got[0] != "publish g1/b main" {
		t.Errorf("publish hook runs for g1/b = %q, want exactly [publish g1/b main] (PR base main)", got)
	}
	b, err := s.GetBranch(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if b.PublishedOnto != "main" {
		t.Errorf("g1/b published onto %q, want main", b.PublishedOnto)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/b"]; got == "" || got != b.PublishedSHA {
		t.Errorf("remote review/g1/b = %q, want the published commit %q", got, b.PublishedSHA)
	}
	if pushes := publishOnceLines(t, f.pushLog, "refs/heads/review/g1/b"); len(pushes) != 1 {
		t.Errorf("g1/b was pushed %d times (%q), want once", len(pushes), pushes)
	}
	if runs := publishOnceLines(t, f.ciLog, "refs/heads/review/g1/b "); len(runs) != 1 {
		t.Errorf("fake CI ran %d times for g1/b (%q), want once", len(runs), runs)
	}
}
