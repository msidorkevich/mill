// Package testenv holds helpers that keep tests from leaving work behind: git that starts
// no background maintenance, git repositories copied from a template, and waiting shells that
// end on their own and are killed with their test.
package testenv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// gitSettings are the git config entries DisableGitMaintenance adds: no automatic
// maintenance and no automatic gc, so no git run by a test leaves a detached process behind.
var gitSettings = [][2]string{{"maintenance.auto", "false"}, {"gc.auto", "0"}}

// DisableGitMaintenance turns off git's automatic maintenance and gc for every git the
// process starts from now on, through GIT_CONFIG_COUNT and GIT_CONFIG_KEY_n/GIT_CONFIG_VALUE_n.
// Entries already in the environment are kept; the settings are appended after them.
//
// git strips those variables from the receive-pack of a local push, which then starts
// `git maintenance` in the background of the bare remote, where its maintenance.lock comes and
// goes under a later clone. So the settings also go into the config of every repository
// created from now on, through GIT_TEMPLATE_DIR. Call it from TestMain before m.Run.
func DisableGitMaintenance() error {
	n := 0
	if v, ok := os.LookupEnv("GIT_CONFIG_COUNT"); ok && v != "" {
		c, err := strconv.Atoi(v)
		if err != nil || c < 0 {
			return fmt.Errorf("GIT_CONFIG_COUNT=%q is not a count: unset it or set it to a non-negative number", v)
		}
		n = c
	}
	for _, kv := range gitSettings {
		if err := os.Setenv("GIT_CONFIG_KEY_"+strconv.Itoa(n), kv[0]); err != nil {
			return fmt.Errorf("set GIT_CONFIG_KEY_%d: %w", n, err)
		}
		if err := os.Setenv("GIT_CONFIG_VALUE_"+strconv.Itoa(n), kv[1]); err != nil {
			return fmt.Errorf("set GIT_CONFIG_VALUE_%d: %w", n, err)
		}
		n++
	}
	if err := os.Setenv("GIT_CONFIG_COUNT", strconv.Itoa(n)); err != nil {
		return fmt.Errorf("set GIT_CONFIG_COUNT: %w", err)
	}
	dir, err := gitTemplate()
	if err != nil {
		return err
	}
	if err := os.Setenv("GIT_TEMPLATE_DIR", dir); err != nil {
		return fmt.Errorf("set GIT_TEMPLATE_DIR: %w", err)
	}
	return nil
}

// gitTemplateFiles is a git template: git init and git clone copy it into every new
// repository. It has git's own hooks and info directories, without the sample hooks.
var gitTemplateFiles = map[string]string{
	"config":       "[gc]\n\tauto = 0\n[maintenance]\n\tauto = false\n[receive]\n\tautogc = false\n",
	"info/exclude": "",
	"hooks/":       "",
}

// goTestDir matches a path in the temporary directory go test builds a test binary in.
var goTestDir = regexp.MustCompile(`[/\\]go-build\d+[/\\]`)

// templateDir creates a new directory for a template the tests of this binary share, named
// after pattern as in os.MkdirTemp; what names the template in errors. TestMain has no
// cleanup that survives os.Exit, so the directory goes beside the test binary, in the temporary
// directory go test removes after the run. A binary built by hand (go test -c, a debugger)
// has no such directory; its template stays in the system's temporary directory.
func templateDir(pattern, what string) (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("find the test binary to put the %s beside: %w", what, err)
	}
	parent := ""
	if goTestDir.MatchString(exe) {
		parent = filepath.Dir(exe)
	}
	dir, err := os.MkdirTemp(parent, pattern)
	if err != nil {
		return "", fmt.Errorf("create the %s: %w", what, err)
	}
	return dir, nil
}

// gitTemplate writes gitTemplateFiles to a new directory (templateDir) and returns its path.
func gitTemplate() (string, error) {
	dir, err := templateDir("mill-git-template-", "git template")
	if err != nil {
		return "", err
	}
	for name, content := range gitTemplateFiles {
		path := filepath.Join(dir, name)
		if strings.HasSuffix(name, "/") {
			err = os.MkdirAll(path, 0o755)
		} else if err = os.MkdirAll(filepath.Dir(path), 0o755); err == nil {
			err = os.WriteFile(path, []byte(content), 0o644)
		}
		if err != nil {
			return "", fmt.Errorf("write the git template: %w", err)
		}
	}
	return dir, nil
}

// DisableLoadWait sets MILL_GATE_MAX_LOAD=0 for the process and everything it starts, so no
// gate of a test waits for the real machine's load. Call it from TestMain before m.Run.
// Tests of the load wait itself clear the variable with t.Setenv.
func DisableLoadWait() error {
	if err := os.Setenv("MILL_GATE_MAX_LOAD", "0"); err != nil {
		return fmt.Errorf("set MILL_GATE_MAX_LOAD: %w", err)
	}
	return nil
}

// WaitLimitSeconds is the least time a WaitForFileScript loop waits before it gives up.
const WaitLimitSeconds = 60

// WaitForFileScript returns a POSIX shell snippet that polls every 10ms until any of the
// files names in dir exists, then continues with the rest of the script. It gives up and
// exits with status 1 after WaitLimitSeconds, or as soon as dir is gone (its test's temporary
// directory removed), so a shell its test left behind ends on its own.
//
// It counts its completed sleeps instead of reading the clock: the end used to be computed
// with one call of date, and when that call failed under load the end was 60 seconds after
// 1970, so the script gave up at once. A failed sleep does not count, so no failed command
// and no clock change can end the wait early.
func WaitForFileScript(dir string, names ...string) string {
	var conds []string
	for _, n := range names {
		conds = append(conds, "[ ! -e "+Quote(filepath.Join(dir, n))+" ]")
	}
	return "testenv_slept=0; " +
		"while " + strings.Join(conds, " && ") + "; do " +
		"if [ ! -d " + Quote(dir) + " ] || [ \"$testenv_slept\" -ge " + strconv.Itoa(WaitLimitSeconds*100) + " ]; then exit 1; fi; " +
		"if sleep 0.01; then testenv_slept=$((testenv_slept + 1)); fi; done"
}

// WaitForFileUntilGoneScript is WaitForFileScript without the time limit: it polls every 10ms
// until any of the files names in dir exists, then continues with the rest of the script, and
// exits with status 1 only once dir is gone. Use it for a barrier whose release the test
// decides however long the machine takes to get there, in a shell the test kills or whose
// dir its cleanup removes; a time limit there would end the barrier on its own under load.
func WaitForFileUntilGoneScript(dir string, names ...string) string {
	var conds []string
	for _, n := range names {
		conds = append(conds, "[ ! -e "+Quote(filepath.Join(dir, n))+" ]")
	}
	return "while " + strings.Join(conds, " && ") + "; do " +
		"if [ ! -d " + Quote(dir) + " ]; then exit 1; fi; sleep 0.01; done"
}

// Quote quotes s for a POSIX shell.
func Quote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Groups starts shell snippets in their own process groups and kills those groups when its
// test ends.
type Groups struct{ dir string }

// NewGroups returns a Groups whose process groups are killed in t.Cleanup, before the
// temporary directories the test created earlier are removed.
func NewGroups(t testing.TB) *Groups {
	t.Helper()
	g := &Groups{dir: t.TempDir()}
	t.Cleanup(func() {
		if err := g.kill(); err != nil {
			t.Error(err)
		}
	})
	return g
}

// Script wraps body so it runs in its own process group without job control: the shell
// starts sh -c body in the background through the pgrun helper (PgrunPrefix), which makes it
// the leader of a new group and execs in place, so its pid ($! to the wrapper) is the group
// id. That sh records its pid ($$, equal to $!) before running body; it does so itself
// because only then does the group exist, so a kill at cleanup never finds a recorded group
// missing while the body is still to start. The wrapper waits for body and exits with its
// status.
func (g *Groups) Script(body string) string {
	inner := ": > " + Quote(g.dir) + "/$$; " + body
	return PgrunPrefix() + " sh -c " + Quote(inner) + " & wait $!"
}

// kill sends SIGKILL to every process group a Script recorded.
func (g *Groups) kill() error {
	entries, err := os.ReadDir(g.dir)
	if err != nil {
		return fmt.Errorf("list the test's process groups in %s: %w", g.dir, err)
	}
	var errs []error
	for _, e := range entries {
		pgid, err := strconv.Atoi(e.Name())
		if err != nil || pgid <= 1 {
			errs = append(errs, fmt.Errorf("%s in %s is not a process group id", e.Name(), g.dir))
			continue
		}
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !groupGone(err) {
			errs = append(errs, fmt.Errorf("kill process group %d: %w: stop it by hand", pgid, err))
		}
	}
	return errors.Join(errs...)
}

// groupGone reports whether a kill error means the group has no live member. The groups
// are the test's own processes, so EPERM only comes from macOS, where kill on a group
// whose members have all exited but are not yet reaped fails with EPERM.
func groupGone(err error) bool {
	return errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM)
}
