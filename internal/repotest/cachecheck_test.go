package repotest

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ccFakeGo is the fake `go` put on PATH. It logs every call and prints canned output from
// files in $CC_DIR: <kind>.<tree>.json (stdout), <kind>.<tree>.err (stderr, @ROOT@ replaced
// by the tree's root), <kind>.<tree>.rc (exit status) and hang.<kind>.<tree> (wait until
// killed, or until $CC_DIR is removed with its test, never for a fixed time).
// kind is "all" for a run of package patterns (./... or the ./dir patterns of PKGS) and
// "one.<package with / as _>" for a single import path; tree is "checkout" or "tree".
const ccFakeGo = `#!/bin/sh
for last; do :; done
if [ "${last#./}" != "$last" ]; then kind=all; else kind=one.$(printf '%s' "$last" | tr / _); fi
if [ "$PWD" = "$CC_CHECKOUT" ]; then tree=checkout; else tree=tree; fi
old=no
if [ -n "$(find data.txt -mtime +365 2>/dev/null)" ]; then old=yes; fi
echo "$kind $tree args=$* GODEBUG=$GODEBUG GOFLAGS=$GOFLAGS TOUCH=${TOUCH-unset} PKGS=${PKGS-unset} old=$old" >>"$CC_DIR/calls.log"
if [ -e "$CC_DIR/hang.$kind.$tree" ]; then
	: >"$CC_DIR/started"
	while [ -d "$CC_DIR" ]; do sleep 0.01; done
	exit 1
fi
[ -f "$CC_DIR/$kind.$tree.err" ] && sed "s|@ROOT@|$PWD|g" "$CC_DIR/$kind.$tree.err" >&2
[ -f "$CC_DIR/$kind.$tree.json" ] && cat "$CC_DIR/$kind.$tree.json"
rc=0
[ -f "$CC_DIR/$kind.$tree.rc" ] && rc=$(cat "$CC_DIR/$kind.$tree.rc")
exit "$rc"
`

const ccRepotest = "github.com/msidorkevich/mill/internal/repotest"

// ccEnv is a temporary git repository holding a copy of the script, plus the fake go.
type ccEnv struct {
	t      testing.TB
	repo   string // the checkout, symlinks resolved
	dir    string // canned output and call log
	bin    string
	tmpdir string // TMPDIR of the script
}

func ccGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = ccGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func ccGitEnv() []string {
	return append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com",
		"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0",
	)
}

func ccNew(t testing.TB) *ccEnv {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e := &ccEnv{t: t, repo: filepath.Join(base, "repo"), dir: filepath.Join(base, "canned"),
		bin: filepath.Join(base, "bin"), tmpdir: filepath.Join(base, "tmp")}
	for _, d := range []string{e.repo, e.dir, e.bin, e.tmpdir, filepath.Join(e.repo, "scripts")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	testenv.WriteExecutable(t, filepath.Join(e.repo, "scripts", "cachecheck.sh"), repoFile(t, "scripts/cachecheck.sh"))
	e.write(filepath.Join(e.repo, "scripts", "cachecheck-allowed.txt"), "# comment\n"+ccRepotest+"\n")
	e.write(filepath.Join(e.repo, "data.txt"), "data\n")
	e.write(filepath.Join(e.repo, "go.mod"), "module example\n")
	testenv.WriteExecutable(t, filepath.Join(e.bin, "go"), []byte(ccFakeGo))
	ccGit(t, e.repo, "init", "-q")
	ccGit(t, e.repo, "add", "-A")
	ccGit(t, e.repo, "commit", "-q", "-m", "init")
	// Default scenario: everything but repotest is cached in the second run.
	e.set("all.checkout.json", ccPkg("example/foo", true)+ccPkg(ccRepotest, false))
	e.set("all.tree.json", ccPkg("example/foo", true)+ccPkg(ccRepotest, false))
	return e
}

func (e *ccEnv) write(path, body string) {
	e.t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// set writes a canned file for the fake go.
func (e *ccEnv) set(name, body string) { e.write(filepath.Join(e.dir, name), body) }

// ccPkg returns the JSON events of one package that passed.
func ccPkg(pkg string, cached bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, `{"Time":"2026-01-01T00:00:00Z","Action":"start","Package":%q}`+"\n", pkg)
	fmt.Fprintf(&b, `{"Time":"2026-01-01T00:00:00Z","Action":"run","Package":%q,"Test":"TestX"}`+"\n", pkg)
	fmt.Fprintf(&b, `{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":%q,"Test":"TestX","Elapsed":0}`+"\n", pkg)
	suffix := "0.010s"
	if cached {
		suffix = "(cached)"
	}
	fmt.Fprintf(&b, `{"Time":"2026-01-01T00:00:00Z","Action":"output","Package":%q,"Output":"ok  \t%s\t%s\n"}`+"\n", pkg, pkg, suffix)
	fmt.Fprintf(&b, `{"Time":"2026-01-01T00:00:00Z","Action":"pass","Package":%q,"Elapsed":0.01}`+"\n", pkg)
	return b.String()
}

func (e *ccEnv) cmd(env ...string) *exec.Cmd {
	cmd := exec.Command("sh", "scripts/cachecheck.sh")
	cmd.Dir = e.repo
	cmd.Env = append(ccGitEnv(), "PATH="+e.bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CC_DIR="+e.dir, "CC_CHECKOUT="+e.repo, "TMPDIR="+e.tmpdir, "GOFLAGS=-mod=mod",
		"TOUCH=") // not the TOUCH=1 of a caller
	cmd.Env = append(cmd.Env, env...)
	return cmd
}

// run runs the script and returns its combined output and exit code.
func (e *ccEnv) run(env ...string) (string, int) {
	e.t.Helper()
	out, err := e.cmd(env...).CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	ee, ok := err.(*exec.ExitError)
	if !ok {
		e.t.Fatalf("run the script: %v", err)
	}
	return string(out), ee.ExitCode()
}

func (e *ccEnv) calls() []string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.dir, "calls.log"))
	if err != nil {
		e.t.Fatalf("read the fake go's call log: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// ccCall returns the logged call of the given kind and tree without its kind and tree.
func (e *ccEnv) ccCall(kind, tree string) string {
	e.t.Helper()
	for _, c := range e.calls() {
		if strings.HasPrefix(c, kind+" "+tree+" ") {
			return strings.TrimPrefix(c, kind+" "+tree+" ")
		}
	}
	e.t.Fatalf("no %s run in %s, calls: %q", kind, tree, e.calls())
	return ""
}

// assertClean checks that no worktree and no temporary directory is left behind.
func (e *ccEnv) assertClean() {
	e.t.Helper()
	list := ccGit(e.t, e.repo, "worktree", "list", "--porcelain")
	if n := strings.Count(list, "worktree "); n != 1 {
		e.t.Errorf("git worktree list shows %d worktrees, want 1:\n%s", n, list)
	}
	left, err := os.ReadDir(e.tmpdir)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(left) != 0 {
		e.t.Errorf("the script left %d entries in TMPDIR, first: %s", len(left), left[0].Name())
	}
}

func TestCacheCheckPassesWhenOnlyAllowedPackagesRerun(t *testing.T) {
	e := ccNew(t)
	out, code := e.run()
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
	if !strings.Contains(out, ccRepotest) {
		t.Errorf("output does not name the rerun package %s:\n%s", ccRepotest, out)
	}
	e.assertClean()
}

func TestCacheCheckFailsAndNamesTheChangedInputOfAPackageThatIsNotAllowed(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.json", ccPkg("example/foo", false)+ccPkg(ccRepotest, false))
	e.set("one.example_foo.checkout.err", "noise\nHASH[other]: x\ntestcache: input ID not found\n"+
		"HASH[testInputs]: \"open @ROOT@/foo/data.txt aaaa\\n\"\n"+
		"HASH[testInputs]: \"env FOO_VAR 1111\\n\"\n")
	e.set("one.example_foo.tree.err", "testcache: input ID not found\n"+
		"HASH[testInputs]: \"open @ROOT@/foo/data.txt bbbb\\n\"\n"+
		"HASH[testInputs]: \"env FOO_VAR 1111\\n\"\n")
	out, code := e.run()
	if code == 0 {
		t.Fatalf("exit 0, want non-zero:\n%s", out)
	}
	for _, want := range []string{"example/foo", "open ./foo/data.txt", "not allowed"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "checkout: env FOO_VAR") {
		t.Errorf("an unchanged variable is reported as changed:\n%s", out)
	}
	e.assertClean()
}

func TestCacheCheckNamesAChangedEnvironmentVariable(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.json", ccPkg("example/foo", false)+ccPkg(ccRepotest, false))
	e.set("one.example_foo.checkout.err", "HASH[testInputs]: \"env FOO_VAR 1111\\n\"\n")
	e.set("one.example_foo.tree.err", "HASH[testInputs]: \"env FOO_VAR 2222\\n\"\n")
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "env FOO_VAR") {
		t.Fatalf("exit %d, want non-zero naming FOO_VAR:\n%s", code, out)
	}
}

func TestCacheCheckSaysSoWhenNoReasonIsFound(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.json", ccPkg("example/foo", false)+ccPkg(ccRepotest, false))
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "example/foo") || !strings.Contains(out, "reason: not found") {
		t.Fatalf("exit %d, want non-zero reporting the package without a reason:\n%s", code, out)
	}
}

func TestCacheCheckRunsBothTreesWithIdenticalArgumentsAndEnvironment(t *testing.T) {
	e := ccNew(t)
	if out, code := e.run(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	warm, tree := e.ccCall("all", "checkout"), e.ccCall("all", "tree")
	const want = "args=test -json -timeout=20m ./... GODEBUG=gocachetest=1,gocachehash=1 GOFLAGS=-mod=mod -trimpath"
	if !strings.HasPrefix(warm, want) {
		t.Errorf("warm run = %q, want prefix %q", warm, want)
	}
	if !strings.HasPrefix(tree, want) {
		t.Errorf("worktree run = %q, want prefix %q", tree, want)
	}
}

func TestCacheCheckRemovesTheWorktreeAfterAFailedRun(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.rc", "1\n")
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "go test failed") {
		t.Fatalf("exit %d, want non-zero naming the failed test run:\n%s", code, out)
	}
	e.assertClean()
}

func TestCacheCheckFailsWhenTheWarmRunFails(t *testing.T) {
	e := ccNew(t)
	e.set("all.checkout.rc", "1\n")
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "warm run") {
		t.Fatalf("exit %d, want non-zero naming the warm run:\n%s", code, out)
	}
	e.assertClean()
}

func TestCacheCheckRemovesTheWorktreeAfterSIGTERM(t *testing.T) {
	e := ccNew(t)
	e.set("hang.all.tree", "")
	cmd := e.cmd()
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	exited := false
	t.Cleanup(func() {
		if !exited {
			// The test failed before the script ended: stop it, then wait so nothing is left.
			if err := cmd.Process.Kill(); err != nil {
				t.Errorf("kill the script: %v", err)
			}
			<-done
		}
	})
	testenv.Eventually(t, "the worktree run to start", func() bool {
		_, err := os.Stat(filepath.Join(e.dir, "started"))
		return err == nil
	})
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	err := testenv.Receive(t, "the script's exit after SIGTERM", done)
	exited = true
	if err == nil {
		t.Errorf("exit 0 after SIGTERM, want non-zero")
	}
	e.assertClean()
}

func TestCacheCheckLimitedByPKGSTestsOnlyThosePackagesInBothTrees(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.json", ccPkg("example/foo", true))
	e.set("all.checkout.json", ccPkg("example/foo", true))
	out, code := e.run("PKGS=./foo ./bar")
	if code != 0 {
		t.Fatalf("exit %d, want 0:\n%s", code, out)
	}
	const want = "args=test -json -timeout=20m ./foo ./bar GODEBUG="
	for _, tree := range []string{"checkout", "tree"} {
		if c := e.ccCall("all", tree); !strings.HasPrefix(c, want) {
			t.Errorf("%s run = %q, want prefix %q", tree, c, want)
		}
	}
	for _, c := range e.calls() {
		if strings.Contains(c, "./...") {
			t.Errorf("a run tested ./... although PKGS limits the packages: %s", c)
		}
		if !strings.Contains(c, " PKGS=unset ") {
			t.Errorf("PKGS reaches the tests the script runs: %s", c)
		}
	}
	if !strings.Contains(out, "cached: example/foo\n") || !strings.Contains(out, "1 of 1 packages cached") {
		t.Errorf("output does not report the one limited package cached:\n%s", out)
	}
	e.assertClean()
}

func TestCacheCheckTouchChangesModTimesInTheWorktreeOnly(t *testing.T) {
	e := ccNew(t)
	if out, code := e.run("TOUCH=1"); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if c := e.ccCall("all", "checkout"); !strings.HasSuffix(c, "old=no") {
		t.Errorf("the checkout's files were touched: %s", c)
	}
	if c := e.ccCall("all", "tree"); !strings.HasSuffix(c, "old=yes") {
		t.Errorf("the worktree's files were not touched: %s", c)
	}
	for _, c := range e.calls() {
		if !strings.Contains(c, " TOUCH=unset ") {
			t.Errorf("TOUCH reaches the tests the script runs: %s", c)
		}
	}
}

func TestCacheCheckLeavesModTimesAloneWithoutTouch(t *testing.T) {
	e := ccNew(t)
	if out, code := e.run(); code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	if c := e.ccCall("all", "tree"); !strings.HasSuffix(c, "old=no") {
		t.Errorf("worktree files have old times without TOUCH=1: %s", c)
	}
}

func TestCacheCheckFailsWhenTheAllowedListIsMissing(t *testing.T) {
	e := ccNew(t)
	if err := os.Remove(filepath.Join(e.repo, "scripts", "cachecheck-allowed.txt")); err != nil {
		t.Fatal(err)
	}
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "allowed list") || !strings.Contains(out, "missing") {
		t.Fatalf("exit %d, want non-zero naming the missing list:\n%s", code, out)
	}
	e.assertClean()
}

func TestCacheCheckWithAnEmptyAllowedListFailsOnEveryRerun(t *testing.T) {
	e := ccNew(t)
	e.write(filepath.Join(e.repo, "scripts", "cachecheck-allowed.txt"), "# nothing\n\n")
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "rerun (NOT allowed): "+ccRepotest) {
		t.Fatalf("exit %d, want non-zero naming %s as a rerun that is not allowed:\n%s", code, ccRepotest, out)
	}
	e.assertClean()
}

func TestCacheCheckWithAnEmptyAllowedListPassesWhenEverythingIsCached(t *testing.T) {
	e := ccNew(t)
	e.write(filepath.Join(e.repo, "scripts", "cachecheck-allowed.txt"), "# nothing\n\n")
	e.set("all.tree.json", ccPkg("example/foo", true)+ccPkg(ccRepotest, true))
	out, code := e.run()
	if code != 0 {
		t.Fatalf("exit %d, want 0 when every package is cached:\n%s", code, out)
	}
	for _, want := range []string{"cached: example/foo\n", "cached: " + ccRepotest + "\n", "2 of 2 packages cached"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "rerun (") {
		t.Errorf("output names a rerun package, though every package is cached:\n%s", out)
	}
	e.assertClean()
}

func TestCacheCheckFailsWhenTheSecondRunReportsNoPackages(t *testing.T) {
	e := ccNew(t)
	e.set("all.tree.json", "")
	out, code := e.run()
	if code == 0 || !strings.Contains(out, "no packages") {
		t.Fatalf("exit %d, want non-zero saying no packages were reported:\n%s", code, out)
	}
	e.assertClean()
}

func TestCacheCheckWarnsAboutUncommittedChanges(t *testing.T) {
	e := ccNew(t)
	e.write(filepath.Join(e.repo, "data.txt"), "changed\n")
	out, code := e.run()
	if code != 0 || !strings.Contains(out, "uncommitted changes") {
		t.Fatalf("exit %d, want 0 with a warning about uncommitted changes:\n%s", code, out)
	}
}
