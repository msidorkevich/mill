package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ciProbeTHook is the fake status hook: it records the probe branch as the bare remote holds
// it and prints the state written in <dir>/state, with a failing check on failure. A
// <dir>/next replaces the state after the call that read it.
const ciProbeTHook = `#!/bin/sh
cat > "$D/stdin.json"
git --git-dir="$BARE" ls-tree -r --name-only refs/heads/review/g1/ci-probe > "$D/tree" 2>&1
git --git-dir="$BARE" log --first-parent --format=%s refs/heads/review/g1/ci-probe > "$D/log" 2>&1
state=$(cat "$D/state")
echo "$state" >> "$D/states"
if [ -f "$D/next" ]; then mv "$D/next" "$D/state"; fi
if [ "$state" = failure ]; then
	echo '{"schema":"mill/status@1","state":"failure","url":"","checks":[{"name":"unit","state":"failure","url":"https://ci.example/unit","summary":"3 failed"},{"name":"lint","state":"success"}]}'
else
	echo '{"schema":"mill/status@1","state":"'"$state"'","url":"","checks":[]}'
fi
`

// ciProbeTEnv is a repo whose goal g1 (the fan-in plan: a and b, then c on both) is verified,
// with a bare remote and the fake status hook reporting state.
type ciProbeTEnv struct {
	root, bare, dir string
}

// ciProbeTSetup builds the repo with ci_probe_timeout set to timeout and makes the probe
// poll every millisecond. Tests calling it must not run in parallel.
func ciProbeTSetup(t *testing.T, state, timeout string) ciProbeTEnv {
	t.Helper()
	old := ciProbePoll
	ciProbePoll = time.Millisecond
	t.Cleanup(func() { ciProbePoll = old })
	shortApproveGateSlotPoll(t)

	dir := t.TempDir()
	bare := filepath.Join(t.TempDir(), "remote.git")
	hookScript := "#!/bin/sh\nD='" + dir + "' BARE='" + bare + "'\nexport D BARE\n" + strings.TrimPrefix(ciProbeTHook, "#!/bin/sh\n")
	testenv.WriteExecutable(t, filepath.Join(dir, "hook.sh"), []byte(hookScript))
	e := ciProbeTEnv{dir: dir, bare: bare}
	e.setState(t, state)
	extra := `status = "sh '` + filepath.Join(dir, "hook.sh") + `'"
ci_probe_timeout = "` + timeout + `"`
	e.root = goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), extra)
	if r := groupBRun(t, e.root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	gitC(t, e.root, "init", "-q", "--bare", bare)
	gitC(t, e.root, "remote", "add", "origin", bare)
	gitC(t, e.root, "push", "-q", "origin", "main")
	return e
}

func (e ciProbeTEnv) setState(t *testing.T, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, "state"), []byte(state+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e ciProbeTEnv) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, name))
	if err != nil {
		t.Fatalf("the status hook never ran (%v)", err)
	}
	return string(b)
}

// assertProbed checks the hook saw the probe branch holding a, b and c merged onto main in
// dependency order, and that the branch is gone from the remote now.
func (e ciProbeTEnv) assertProbed(t *testing.T) {
	t.Helper()
	tree := e.read(t, "tree")
	for _, f := range []string{"a.txt", "b.txt", "c.txt"} {
		if !strings.Contains(tree, f+"\n") {
			t.Errorf("probe branch tree lacks %s:\n%s", f, tree)
		}
	}
	log := strings.Split(strings.TrimSpace(e.read(t, "log")), "\n")
	var merges []string
	for _, l := range log {
		if strings.HasPrefix(l, "mill: combined check merges ") {
			merges = append([]string{l}, merges...)
		}
	}
	want := []string{"(g1/a)", "(g1/b)", "(g1/c)"}
	if len(merges) != len(want) {
		t.Fatalf("probe branch merges = %q, want one each of %v", merges, want)
	}
	for i, w := range want {
		if !strings.HasSuffix(merges[i], w) {
			t.Errorf("merge %d = %q, want it to merge %s", i+1, merges[i], w)
		}
	}
	if !strings.Contains(e.read(t, "stdin.json"), `"ci_probe":true`) {
		t.Errorf("status hook stdin is not the CI probe document:\n%s", e.read(t, "stdin.json"))
	}
	if sha := remoteRefs(t, e.bare)["refs/heads/review/g1/ci-probe"]; sha != "" {
		t.Errorf("review/g1/ci-probe left on the remote at %s", sha)
	}
}

func (e ciProbeTEnv) assertNothingPublished(t *testing.T, r result) {
	t.Helper()
	for ref := range remoteRefs(t, e.bare) {
		if strings.HasPrefix(ref, "refs/heads/review/") {
			t.Errorf("remote has %s though nothing may be published", ref)
		}
	}
	if strings.Contains(r.stdout, "Published ") {
		t.Errorf("output reports a publish:\n%s", r.stdout)
	}
}

// Not parallel: it shortens ciProbePoll for the package.
func TestCIProbeGreenPublishesGoalAndDeletesProbeBranch(t *testing.T) {
	e := ciProbeTSetup(t, "pending", "1m")
	// CI is pending at the first poll and green at the next.
	if err := os.WriteFile(filepath.Join(e.dir, "next"), []byte("success\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r := groupBRun(t, e.root, "review", "approve", "--goal", "g1", "--ci-probe")
	if r.code != ExitOK {
		t.Fatalf("approve --ci-probe: %+v", r)
	}
	if !strings.Contains(r.stdout, "CI probe green at ") {
		t.Errorf("stdout lacks the green line:\n%s", r.stdout)
	}
	if got := e.read(t, "states"); got != "pending\nsuccess\n" {
		t.Errorf("status hook states = %q, want pending then success", got)
	}
	e.assertProbed(t)
	// As with `review approve --goal`: a and b publish, the fan-in c queues for them to land.
	refs := remoteRefs(t, e.bare)
	for _, id := range []string{"a", "b"} {
		if refs["refs/heads/review/g1/"+id] == "" {
			t.Errorf("g1/%s not published: %v\n%s", id, refs, r.stdout)
		}
	}
	if !strings.Contains(r.stdout, "approved g1/c: queued") {
		t.Errorf("g1/c was not approved and queued:\n%s", r.stdout)
	}
	if green, pub := strings.Index(r.stdout, "CI probe green"), strings.Index(r.stdout, "Published g1/a"); green < 0 || pub < green {
		t.Errorf("published before the probe was green:\n%s", r.stdout)
	}
}

// Not parallel: it shortens ciProbePoll for the package.
func TestCIProbeRedPublishesNothingAndPrintsFailingChecks(t *testing.T) {
	e := ciProbeTSetup(t, "failure", "1m")
	r := groupBRun(t, e.root, "review", "approve", "--goal", "g1", "--ci-probe")
	if r.code == ExitOK {
		t.Fatalf("approve --ci-probe exited 0 on red CI: %+v", r)
	}
	for _, want := range []string{"CI probe red at ", "  unit  failure  https://ci.example/unit"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "lint") {
		t.Errorf("stdout lists the passing check lint:\n%s", r.stdout)
	}
	e.assertProbed(t)
	e.assertNothingPublished(t, r)
}

// Not parallel: it shortens ciProbePoll for the package.
func TestCIProbeTimeoutPublishesNothing(t *testing.T) {
	e := ciProbeTSetup(t, "pending", "5ms")
	r := groupBRun(t, e.root, "review", "approve", "--goal", "g1", "--ci-probe")
	if r.code == ExitOK {
		t.Fatalf("approve --ci-probe exited 0 though CI never finished: %+v", r)
	}
	if !strings.Contains(r.stdout, "CI probe timed out after 5ms") {
		t.Errorf("stdout does not say the probe timed out:\n%s", r.stdout)
	}
	e.assertProbed(t)
	e.assertNothingPublished(t, r)
}

func TestCIProbeRequiresGoal(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	r := run(t, root, nil, "review", "approve", "g1/a", "--ci-probe")
	if r.code != ExitUsage {
		t.Fatalf("approve <id> --ci-probe: exit %d, want %d (usage): %+v", r.code, ExitUsage, r)
	}
	if !strings.Contains(r.stderr, "--ci-probe needs --goal") || !strings.Contains(r.stderr, "[--ci-probe]") {
		t.Errorf("stderr does not explain the usage error:\n%s", r.stderr)
	}
}
