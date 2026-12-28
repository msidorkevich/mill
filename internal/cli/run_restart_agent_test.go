package cli

import (
	"bytes"
	"context"
	"errors"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/launchagent"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// fakeLaunchctlScript is a launchctl that appends each call to $0.log and keeps the loaded
// service in $0.loaded: print exits 113 (not loaded) when that file is absent.
const fakeLaunchctlScript = `#!/bin/sh
echo "$*" >> "$0.log"
case "$1" in
print) test -f "$0.loaded" || exit 113 ;;
bootstrap) : > "$0.loaded" ;;
bootout) test -f "$0.loaded" || exit 113; rm "$0.loaded" ;;
esac
`

// raEnv returns an Env with a temporary HOME and a fake launchctl, and the path of the fake.
func raEnv(t *testing.T) (Env, string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "launchctl")
	testenv.WriteExecutable(t, bin, []byte(fakeLaunchctlScript))
	env := Env{Home: t.TempDir(), SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		LookPath: func(file string) (string, error) {
			if file == "launchctl" {
				return bin, nil
			}
			return exec.LookPath(file)
		}}
	return env, bin
}

// launchctlCalls returns the calls the fake launchctl at bin got, one per line.
func launchctlCalls(t *testing.T, bin string) []string {
	t.Helper()
	b, err := os.ReadFile(bin + ".log")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// raPlist returns the restart agent's plist under home and whether there is one.
func raPlist(t *testing.T, home string) (string, bool) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(home, "Library", "LaunchAgents", "*.plist"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) > 1 {
		t.Fatalf("more than one agent: %q", files)
	}
	if len(files) == 0 {
		return "", false
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b), true
}

// landGoal1 marks the tasks of g1, which rwRepo approves but never runs, landed: the run's
// goal g2 is then the only goal of the repository with unfinished work.
func landGoal1(t *testing.T, root string) {
	t.Helper()
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		setStatus(t, root, id, store.TaskLanded)
	}
}

// onDarwin makes `mill run` take the system for macOS until the test ends. Tests that use it
// do not run in parallel.
func onDarwin(t *testing.T) {
	old := restartAgentGOOS
	restartAgentGOOS = "darwin"
	t.Cleanup(func() { restartAgentGOOS = old })
}

func TestRestartAtLoginRunInstallsAgentAndRemovesItWhenGoalsLand(t *testing.T) {
	onDarwin(t)
	root, _ := rwRepo(t, "restart_at_login = true\n")
	landGoal1(t, root)
	env, bin := raEnv(t)

	r := runEnv(t, root, env, "run", "g2", "--no-watch")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	plist, ok := raPlist(t, env.Home)
	if !ok {
		t.Fatalf("no agent installed under the temporary HOME\nstderr: %s", r.stderr)
	}
	for _, want := range []string{
		"<key>RunAtLoad</key>\n\t<true/>",
		"<string>run</string>\n\t\t<string>g2</string>\n\t\t<string>--retry-blocked</string>\n\t</array>",
		"<key>WorkingDirectory</key>\n\t<string>" + root + "</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist lacks %q:\n%s", want, plist)
		}
	}
	calls := launchctlCalls(t, bin)
	if !slicesHasPrefix(calls, "bootstrap gui/") {
		t.Errorf("launchctl calls = %q, want a bootstrap", calls)
	}
	// g2/a is published, not landed: the agent stays after the run.
	if slicesHasPrefix(calls, "bootout ") {
		t.Errorf("launchctl calls = %q, want no bootout while g2 has not landed", calls)
	}

	// A watching run of g2: the goal lands while the run watches it, and the run removes the
	// agent as it ends.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	env.RunWatch = true
	env.KeepWait = func(ctx context.Context, _ time.Duration) bool {
		if waits++; waits == 1 {
			setStatus(t, root, "g2/a", store.TaskLanded)
		}
		return rwSleep(ctx)
	}
	var out, errb bytes.Buffer
	env.Stdout, env.Stderr, env.Dir = &out, &errb, root
	Run(ctx, env, []string{"run", "g2"})
	if !strings.Contains(out.String(), "Landed: g2") {
		t.Errorf("the watching run did not see g2 land\nstdout: %s\nstderr: %s", out.String(), errb.String())
	}
	if _, ok := raPlist(t, env.Home); ok {
		t.Errorf("agent still installed after g2 landed\nstdout: %s\nstderr: %s", out.String(), errb.String())
	}
	if calls := launchctlCalls(t, bin); !slicesHasPrefix(calls, "bootout gui/") {
		t.Errorf("launchctl calls = %q, want a bootout", calls)
	}
}

func TestRestartAtLoginOffNeverCallsLaunchctl(t *testing.T) {
	onDarwin(t)
	root, _ := rwRepo(t, "")
	env, bin := raEnv(t)
	if r := runEnv(t, root, env, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if calls := launchctlCalls(t, bin); len(calls) != 0 {
		t.Errorf("launchctl called with restart_at_login off: %q", calls)
	}
	if _, ok := raPlist(t, env.Home); ok {
		t.Error("agent installed with restart_at_login off")
	}
}

func TestRestartAtLoginIgnoredOffDarwin(t *testing.T) {
	old := restartAgentGOOS
	restartAgentGOOS = "linux"
	t.Cleanup(func() { restartAgentGOOS = old })
	root, _ := rwRepo(t, "restart_at_login = true\n")
	env, bin := raEnv(t)
	if r := runEnv(t, root, env, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if calls := launchctlCalls(t, bin); len(calls) != 0 {
		t.Errorf("launchctl called off macOS: %q", calls)
	}
}

// slicesHasPrefix reports whether a line of lines starts with prefix.
func slicesHasPrefix(lines []string, prefix string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, prefix) {
			return true
		}
	}
	return false
}

// plistValues returns the ProgramArguments and EnvironmentVariables of the plist at p.
func plistValues(t *testing.T, p string) (argv []string, vars map[string]string) {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>(.*?)</array>`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("plist has no ProgramArguments:\n%s", b)
	}
	for _, s := range regexp.MustCompile(`<string>(.*?)</string>`).FindAllSubmatch(m[1], -1) {
		argv = append(argv, html.UnescapeString(string(s[1])))
	}
	vars = map[string]string{}
	if m := regexp.MustCompile(`(?s)<key>EnvironmentVariables</key>\s*<dict>(.*?)</dict>`).FindSubmatch(b); m != nil {
		for _, kv := range regexp.MustCompile(`(?s)<key>(.*?)</key>\s*<string>(.*?)</string>`).FindAllSubmatch(m[1], -1) {
			vars[html.UnescapeString(string(kv[1]))] = html.UnescapeString(string(kv[2]))
		}
	}
	return argv, vars
}

// launchAtBootstrap makes the agent's launchctl start the agent's program the way launchd
// does with RunAtLoad: on bootstrap, `mill <args>` of the plist's ProgramArguments runs in the
// plist's working directory with its environment variables. Each start's result goes to
// started.
func launchAtBootstrap(t *testing.T, root string, started chan<- result) {
	old := restartAgentExec
	restartAgentExec = func(path string) launchagent.Launchctl {
		run := old(path)
		return func(ctx context.Context, args ...string) (string, int, error) {
			out, code, err := run(ctx, args...)
			if err != nil || code != 0 || len(args) < 3 || args[0] != "bootstrap" {
				return out, code, err
			}
			argv, vars := plistValues(t, args[2])
			var o, e bytes.Buffer
			env := Env{Stdout: &o, Stderr: &e, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
				Getenv: func(k string) string {
					if v, ok := vars[k]; ok {
						return v
					}
					return os.Getenv(k)
				}}
			c := Run(context.WithoutCancel(ctx), env, argv[1:])
			started <- result{code: c, stdout: o.String(), stderr: e.String()}
			return out, code, err
		}
	}
	t.Cleanup(func() { restartAgentExec = old })
}

func TestRestartAtLoginAgentStartedWhileRunIsLiveRetriesNothing(t *testing.T) {
	onDarwin(t)
	root, _ := rwRepo(t, "restart_at_login = true\n")
	landGoal1(t, root)
	setStatus(t, root, "g2/a", store.TaskBlocked)
	env, _ := raEnv(t)
	started := make(chan result, 4)
	launchAtBootstrap(t, root, started)

	r := runEnv(t, root, env, "run", "g2", "--no-watch")
	// Bootstrap runs inside `mill run`, the only sender: once runEnv returned, no start
	// can arrive any more.
	runReturned := make(chan struct{})
	close(runReturned)
	agent := testenv.ReceiveUntil(t, "the agent started by bootstrap", started,
		testenv.End{What: "mill run returned", C: runReturned})
	if agent.code != ExitOK || !strings.Contains(agent.stdout, "nothing to restart") {
		t.Errorf("the agent's run while `mill run` is live: %+v", agent)
	}
	if got := taskStatuses(t, root, "g2/a")["g2/a"]; got != store.TaskBlocked {
		t.Errorf("g2/a = %s after the agent started, want it still blocked (no retry)\nrun: %+v\nagent: %+v", got, r, agent)
	}
}

func TestRestartAtLoginAgentCoversEveryUnfinishedGoal(t *testing.T) {
	onDarwin(t)
	// rwRepo approves g1 too and leaves it unrun: its work is unfinished.
	root, _ := rwRepo(t, "restart_at_login = true\n")
	env, bin := raEnv(t)

	if r := runEnv(t, root, env, "run", "g2", "--no-watch"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	plist, ok := raPlist(t, env.Home)
	if !ok {
		t.Fatal("no agent installed")
	}
	if want := "<string>run</string>\n\t\t<string>--retry-blocked</string>\n\t</array>"; !strings.Contains(plist, want) {
		t.Errorf("with g1 and g2 unfinished the agent must run every goal (%q):\n%s", want, plist)
	}

	// g2 lands while a run of g2 watches it; g1 still holds work, so the agent stays.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	env.RunWatch = true
	env.KeepWait = func(ctx context.Context, _ time.Duration) bool {
		if waits++; waits == 1 {
			setStatus(t, root, "g2/a", store.TaskLanded)
		}
		return rwSleep(ctx)
	}
	var out, errb bytes.Buffer
	env.Stdout, env.Stderr, env.Dir = &out, &errb, root
	Run(ctx, env, []string{"run", "g2"})
	if !strings.Contains(out.String(), "Landed: g2") {
		t.Fatalf("the watching run did not see g2 land\nstdout: %s\nstderr: %s", out.String(), errb.String())
	}
	if _, ok := raPlist(t, env.Home); !ok {
		t.Errorf("agent removed when g2 landed although g1 is unfinished\nstderr: %s", errb.String())
	}
	if calls := launchctlCalls(t, bin); slicesHasPrefix(calls, "bootout ") {
		t.Errorf("launchctl calls = %q, want no bootout while g1 is unfinished", calls)
	}
}
