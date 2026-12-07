package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
)

// wsWireUseMillWorkspace configures the herdr host with the workspace labelled "mill".
func wsWireUseMillWorkspace(t *testing.T, root string) {
	t.Helper()
	p := project.PathsAt(root)
	b, err := os.ReadFile(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p.Config, append(b, []byte("[host]\nkind = \"herdr\"\nworkspace = \"mill\"\nkeep_failed = \"0s\"\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
}

// wsWireEnv is the environment of a mill started in the herdr workspace w9 ("other"), and
// the log of its fake herdr.
func wsWireEnv(t *testing.T) (Env, string) {
	t.Helper()
	lookPath, log := fakeHerdr(t)
	return Env{Getenv: fakeGetenv(map[string]string{"HERDR_ENV": "1", "HERDR_WORKSPACE_ID": "w9"}), LookPath: lookPath}, log
}

// wsWireSettled polls until the fake herdr has run at least want panes and every pane it ran
// has ended (one pane.done line per logged `pane run`), and returns herdr.log then. The
// panes run in the background, so herdr.log and the temporary directories are only final
// once they have ended.
func wsWireSettled(t *testing.T, log string, want int) []byte {
	t.Helper()
	done := filepath.Join(filepath.Dir(log), "pane.done")
	deadline := time.Now().Add(30 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		b, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		d, err := os.ReadFile(done)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		runs := 0
		for _, line := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(line, "pane run ") {
				runs++
			}
		}
		ended := bytes.Count(d, []byte("\n"))
		if runs >= want && ended == runs {
			return b
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fake herdr ran %d panes (want >= %d) and %d of them ended; herdr.log:\n%s", runs, want, ended, b)
		}
		<-tick.C
	}
}

// wsWireTabCreates waits for the fake herdr to settle (wsWireSettled) and returns the logged
// `tab create` calls, failing unless each one opens in the workspace w8.
func wsWireTabCreates(t *testing.T, log string, wantPanes int) []string {
	t.Helper()
	b := wsWireSettled(t, log, wantPanes)
	var creates []string
	for _, line := range strings.Split(string(b), "\n") {
		if !strings.HasPrefix(line, "tab create ") {
			continue
		}
		if !strings.Contains(line, "--workspace w8 ") {
			t.Errorf("tab opened outside the configured workspace: %s", line)
		}
		creates = append(creates, line)
	}
	return creates
}

// wsWireHostedRunner starts a no-op process on the host before each fake agent run, as the
// claude runner starts its agent there. The fake runner alone never uses the host.
type wsWireHostedRunner struct {
	runner.Runner
	host host.Host
}

func (r wsWireHostedRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	h, err := r.host.Start(ctx, host.ProcSpec{Name: req.Name, Argv: []string{"true"}, Dir: req.Dir, LogDir: req.LogDir})
	if err != nil {
		return runner.Result{}, fmt.Errorf("start %s on the host: %w", req.Name, err)
	}
	exit, err := h.Wait()
	if err != nil || exit.Code != 0 {
		return runner.Result{}, fmt.Errorf("run %s on the host: exit %+v: %v", req.Name, exit, err)
	}
	return r.Runner.Run(ctx, req)
}

// Not parallel: it replaces newRunnersFn.
func TestRunOpensAgentAndGateTabsInConfiguredWorkspace(t *testing.T) {
	orig := newRunnersFn
	newRunnersFn = func(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
		r, allow, err := orig(cfg, paths, h)
		return wsWireHostedRunner{r, h}, allow, err
	}
	t.Cleanup(func() { newRunnersFn = orig })
	root, tf := taskRepo(t, passScript, 3)
	wsWireUseMillWorkspace(t, root)
	env, log := wsWireEnv(t)
	r := runEnv(t, root, env, "task", "run", "--file", tf)
	if r.code != ExitOK || !strings.Contains(r.stdout, "hello: verified") {
		t.Fatalf("task run: %+v", r)
	}
	creates := wsWireTabCreates(t, log, 3)
	all := strings.Join(creates, "\n")
	for _, label := range []string{"hello a1 implementer", "hello a1 gate", "hello a1 verifier"} {
		if !strings.Contains(all, "--label mill "+label) {
			t.Errorf("no tab for %q:\n%s", label, all)
		}
	}
}

func TestSyncOpensRestackGateTabInConfiguredWorkspace(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	s := openTestStore(t, root)
	commitInWorktree(t, s, "g2/a", "more.txt", "m\n")
	wsWireUseMillWorkspace(t, root)
	env, log := wsWireEnv(t)
	r := runEnv(t, root, env, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b  onto mill/g2/a") {
		t.Fatalf("sync: %+v", r)
	}
	creates := wsWireTabCreates(t, log, 1)
	if len(creates) == 0 {
		t.Fatal("the sync gate opened no herdr tab")
	}
}
