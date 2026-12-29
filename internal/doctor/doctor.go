// Package doctor checks that the machine and the repository are ready for mill.
// It spends no tokens: agent CLIs are only located and asked for local facts (their version
// and, for opencode, its credentials and models); no model is run.
package doctor

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/power"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/shellcmd"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/sysload"
)

// Status of one check.
type Status string

const (
	OK   Status = "ok"
	Warn Status = "warn"
	Fail Status = "fail"
	Skip Status = "skip"
)

// Check is the result of one check.
type Check struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	// TmuxVersion and TmuxSession are set by the host check when the host is tmux:
	// what `tmux -V` printed and the session worker windows open in.
	TmuxVersion string `json:"tmux_version,omitempty"`
	TmuxSession string `json:"tmux_session,omitempty"`
	// HerdrWorkspace is set by the host check when the host is herdr and its workspace
	// resolves: the id worker tabs open in.
	HerdrWorkspace string `json:"herdr_workspace,omitempty"`
}

// Report is the result of all checks.
type Report struct {
	Checks []Check `json:"checks"`
	OK     bool    `json:"ok"` // false if any check failed
	// RepoID is the repository's id, written as Mill-Repo by publish; "" when the store has
	// none yet (mill init or the first publish sets it) or could not be read.
	RepoID string `json:"repo_id"`
}

// MinGit is the oldest git mill supports (merge-tree --write-tree --merge-base, GT1).
var MinGit = [3]int{2, 40, 0}

// Options configure Run. Zero values use the real environment.
type Options struct {
	Dir      string                                            // directory to check from
	GitBin   func() string                                     // git binary mill runs; defaults to gitx.Bin
	LookPath func(string) (string, error)                      // defaults to exec.LookPath
	Output   func(name string, args ...string) (string, error) // runs a command, returns stdout
	Getenv   func(string) string                               // defaults to os.Getenv
	// CombinedOutput runs a command and returns stdout and stderr combined, together with
	// the error (an *exec.ExitError on a non-zero exit) when it fails.
	CombinedOutput func(name string, args ...string) (string, error)
	// OutputEnv runs a command with env added to the process environment and returns its
	// stdout. Opencode commands use it for runner.opencode.data_dir.
	OutputEnv func(env []string, name string, args ...string) (string, error)
	// ProbeTimeout bounds each runner probe (version, login, model listing) run by the default
	// Output, CombinedOutput and OutputEnv; zero means DefaultProbeTimeout.
	ProbeTimeout time.Duration
	// ProbeAfter starts each probe timeout; the returned channel fires when it expires. Nil
	// means time.After. Tests inject it to time a probe out at a moment they choose.
	ProbeAfter func(time.Duration) <-chan time.Time
	// CmdTimeout bounds each doctor_cmds command; zero means DefaultCmdTimeout.
	CmdTimeout time.Duration
	// CmdAfter starts each doctor_cmds timeout; the returned channel fires when it expires.
	// Nil means time.After. Tests inject it to time a command out at a moment they choose.
	CmdAfter func(time.Duration) <-chan time.Time
	// StorePath overrides the shared store path; "" resolves it with project.StorePath from
	// os.Getenv and the home directory.
	StorePath string
	// Memory reads the machine's RAM and swap for the memory check; nil means
	// sysload.System().
	Memory sysload.Probe
	// RunsWarnBytes is the size of .mill/runs above which the runs size check warns; zero
	// means DefaultRunsWarnBytes.
	RunsWarnBytes int64
	// GOOS is the operating system the sleep check runs on; "" means runtime.GOOS. The check
	// reads pmset only on "darwin".
	GOOS string
	// UnitDir is the systemd user unit directory the supervisor check reads; "" means
	// $XDG_CONFIG_HOME/systemd/user, or $HOME/.config/systemd/user.
	UnitDir string
	// LingerDir holds one file per user with linger on; "" means /var/lib/systemd/linger.
	LingerDir string
	// User is the user name whose linger file is checked; "" means $USER, then the current user.
	User string
	// Power reads the power state for the power check; nil means power.Real().
	Power power.Probe
}

// DefaultProbeTimeout bounds each runner probe.
const DefaultProbeTimeout = time.Minute

// DefaultCmdTimeout bounds each doctor_cmds command, which may first download a toolchain.
const DefaultCmdTimeout = 3 * time.Minute

func (o *Options) defaults() { o.defaultsCtx(context.Background()) }

// defaultsCtx fills the zero values of o; the default Output, CombinedOutput and OutputEnv
// run their command under ctx and o.ProbeTimeout.
func (o *Options) defaultsCtx(ctx context.Context) {
	if o.ProbeTimeout <= 0 {
		o.ProbeTimeout = DefaultProbeTimeout
	}
	if o.GitBin == nil {
		o.GitBin = gitx.Bin
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Output == nil {
		o.Output = func(name string, args ...string) (string, error) {
			return ptimeRun(ctx, o.ProbeTimeout, o.ProbeAfter, nil, false, name, args)
		}
	}
	if o.CombinedOutput == nil {
		o.CombinedOutput = func(name string, args ...string) (string, error) {
			return ptimeRun(ctx, o.ProbeTimeout, o.ProbeAfter, nil, true, name, args)
		}
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.Memory == nil {
		o.Memory = sysload.System()
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.RunsWarnBytes <= 0 {
		o.RunsWarnBytes = DefaultRunsWarnBytes
	}
	if o.CmdTimeout <= 0 {
		o.CmdTimeout = DefaultCmdTimeout
	}
	if o.Power == nil {
		o.Power = power.Real()
	}
	if o.OutputEnv == nil {
		o.OutputEnv = func(env []string, name string, args ...string) (string, error) {
			return ptimeRun(ctx, o.ProbeTimeout, o.ProbeAfter, append(os.Environ(), env...), false, name, args)
		}
	}
}

// ptimeExitError is the error of a probe that ran and exited non-zero.
type ptimeExitError struct {
	Cmd    string
	Code   int
	Stderr string
}

func (e *ptimeExitError) Error() string {
	msg := fmt.Sprintf("%s: exit status %d", e.Cmd, e.Code)
	if e.Stderr != "" {
		msg += ": " + e.Stderr
	}
	return msg
}

// ptimeRun runs a probe under ctx and timeout in its own process group, which a timeout or
// cancel kills. after starts the timeout; nil means time.After. env nil means the current
// environment. combined returns stdout and stderr together; otherwise only stdout.
func ptimeRun(ctx context.Context, timeout time.Duration, after func(time.Duration) <-chan time.Time, env []string, combined bool, name string, args []string) (string, error) {
	var stdout, stderr bytes.Buffer
	spec := shellcmd.Spec{Argv: append([]string{name}, args...), Env: env, Stdout: &stdout, Stderr: &stderr, Timeout: timeout, After: after}
	if combined {
		spec.Stderr = &stdout // one writer: no concurrent writes
	}
	res := shellcmd.Run(ctx, spec)
	cmd := strings.Join(spec.Argv, " ")
	out := stdout.String()
	switch {
	case res.TimedOut:
		return out, fmt.Errorf("%s did not answer within %s; check its login or credential helper", cmd, timeout)
	case res.Canceled:
		return out, fmt.Errorf("%s was cancelled before it answered: %w", cmd, ctx.Err())
	case res.Err != nil:
		return out, res.Err
	case res.ExitCode != 0:
		return out, &ptimeExitError{Cmd: cmd, Code: res.ExitCode, Stderr: strings.TrimSpace(stderr.String())}
	}
	return out, nil
}

// Run performs every check. Later checks are skipped when the ones they depend on fail.
func Run(ctx context.Context, opts Options) Report {
	opts.defaultsCtx(ctx)
	var r Report
	add := func(name string, st Status, format string, a ...any) {
		r.Checks = append(r.Checks, Check{Name: name, Status: st, Detail: fmt.Sprintf(format, a...)})
	}

	// git
	gitOK := false
	gitBin := opts.GitBin()
	if _, err := opts.LookPath(gitBin); err != nil {
		add("git", Fail, "git not found at %s: install git or put it on PATH", gitBin)
	} else if out, err := opts.Output(gitBin, "--version"); err != nil {
		add("git", Fail, "git --version failed at %s: %v", gitBin, err)
	} else if v, err := ParseGitVersion(out); err != nil {
		add("git", Fail, "%v (from %s)", err, gitBin)
	} else if !atLeast(v, MinGit) {
		add("git", Fail, "git %s at %s is too old; need >= %s", fmtVer(v), gitBin, fmtVer(MinGit))
	} else {
		add("git", OK, "git %s (>= %s) at %s", fmtVer(v), fmtVer(MinGit), gitBin)
		gitOK = true
	}

	// repository and .mill/
	var paths project.Paths
	repoOK, initOK := false, false
	if !gitOK {
		add("repo", Skip, "needs git")
	} else if root, err := project.GitRoot(opts.Dir); err != nil {
		add("repo", Fail, "%v", err)
	} else {
		add("repo", OK, "%s", root)
		repoOK = true
		paths = project.PathsAt(root)
	}
	if !repoOK {
		add("init", Skip, "needs a git repository")
	} else if _, err := os.Stat(paths.Config); err != nil {
		add("init", Fail, "%v", project.ErrNotInitialized)
	} else {
		add("init", OK, "%s", paths.MillDir)
		initOK = true
	}

	// config
	var cfg config.Config
	cfgOK := false
	if !initOK {
		add("config", Skip, "needs mill init")
	} else if c, err := config.Load(paths.Config); err != nil {
		add("config", Fail, "%v", err)
	} else {
		cfg, cfgOK = c, true
		if strings.TrimSpace(c.CheckCmd) == "" {
			add("config", Warn, "check_cmd is empty: every gate will fail until it is set")
		} else {
			add("config", OK, "check_cmd = %q", c.CheckCmd)
			if w, ok := checkCmdPath(c.CheckCmd); ok {
				r.Checks = append(r.Checks, w)
			}
		}
	}

	// hook_env variables the shell does not set
	if !cfgOK {
		add("hook_env", Skip, "needs a valid config")
	} else {
		r.Checks = append(r.Checks, checkHookEnv(opts, cfg))
	}

	// legacy [sizes], reported only when [models] overrides it. Neither has a default once the
	// file sets one of them, so both being non-empty means the file has both.
	if cfgOK && cfg.Models != nil && len(cfg.Sizes) > 0 {
		var blocks []string
		for _, size := range config.SizeNames {
			if _, ok := cfg.Sizes[size]; ok {
				blocks = append(blocks, "[sizes."+size+"]")
			}
		}
		add("sizes", Warn, "[sizes] is ignored because [models] is set: delete %s from %s", strings.Join(blocks, ", "), paths.Config)
	}

	// restack_gate = "ci" needs the status hook to read the review's checks.
	if cfgOK && cfg.RestackGate == "ci" && !cfg.RestackGateCI() {
		add("restack_gate", Warn, "restack_gate = \"ci\" but no status hook is configured: the keeper falls back to \"local\" and gates restacked tasks itself; set status = \"<command printing mill/status@1 JSON>\" in %s, or set restack_gate = \"local\"", paths.Config)
	}

	// workflow_push, only when the repository tracks files under .github/workflows/
	if repoOK {
		r.Checks = append(r.Checks, checkWorkflowPush(ctx, paths.Root, paths.Config, cfg.ForgeWorkflowPush, cfgOK)...)
	}

	// database
	storePath := ""
	var storeErr error
	if initOK {
		storePath = opts.StorePath
		if storePath == "" {
			storePath, storeErr = project.StorePath(os.Getenv, "", paths.Root)
		}
	}
	if !initOK {
		add("database", Skip, "needs mill init")
	} else if storeErr != nil {
		add("database", Fail, "%v", storeErr)
	} else if _, err := os.Stat(storePath); err != nil {
		add("database", Fail, "%s missing (run mill init)", storePath)
	} else if s, err := store.Open(ctx, storePath, store.Options{}); err != nil {
		add("database", Fail, "%v", err)
	} else {
		dbOK := false
		v, verr := s.SchemaVersion(ctx)
		mode, merr := s.JournalMode(ctx)
		id, idOK, iderr := s.StoredRepoID(ctx, paths.Root)
		s.Close()
		switch {
		case verr != nil || merr != nil:
			add("database", Fail, "read database state: %v", errors.Join(verr, merr))
		case mode != "wal":
			add("database", Fail, "%s: journal mode is %q, want wal", storePath, mode)
		default:
			add("database", OK, "%s (schema v%d, %s mode)", storePath, v, mode)
			dbOK = true
		}
		// The repository id is read, never created: doctor changes nothing.
		switch {
		case iderr != nil:
			add("repo id", Fail, "%v", iderr)
		case !idOK:
			add("repo id", OK, "repository id: none yet; mill init or the first publish sets it")
		default:
			add("repo id", OK, "repository id: %s", id)
			r.RepoID = id
		}
		// goals with unfinished work and no live run
		if dbOK {
			r.Checks = append(r.Checks, checkUncovered(ctx, storePath, store.Repo{Root: paths.Root}, paths.RunLock)...)
		}
	}

	// legacy store
	if initOK && storeErr == nil {
		if legacy, ok := project.LegacyStore(paths, storePath); ok {
			add("legacy store", Warn, "%s is not in the shared store; run mill import", legacy)
		} else {
			add("legacy store", OK, "none")
		}
	}

	// runs size
	if !initOK {
		add("runs size", Skip, "needs mill init")
	} else {
		r.Checks = append(r.Checks, checkRunsSize(paths.Runs, opts.RunsWarnBytes))
	}

	// runner
	if !cfgOK {
		add("runner", Skip, "needs a valid config")
	} else {
		switch cfg.Runner.Kind {
		case "fake":
			p := cfg.Runner.FakeScript
			if !filepath.IsAbs(p) {
				p = filepath.Join(paths.Root, p)
			}
			if _, err := os.Stat(p); err != nil {
				add("runner", Fail, "fake script %s: %v", p, err)
			} else {
				add("runner", OK, "fake runner, script %s", p)
			}
		}
		r.Checks = append(r.Checks, checkClaude(opts, cfg)...)
		r.Checks = append(r.Checks, checkOpencode(opts, cfg)...)
		r.Checks = append(r.Checks, checkCodex(opts, cfg)...)
	}

	// host
	if !cfgOK {
		add("host", Skip, "needs a valid config")
	} else {
		r.Checks = append(r.Checks, checkHost(opts, cfg, paths.Root))
	}

	// gate_nice
	if !cfgOK {
		add("gate_nice", Skip, "needs a valid config")
	} else if cfg.GateNice <= 0 {
		add("gate_nice", OK, "gate_nice = %d: gate commands run without nice", cfg.GateNice)
	} else if p, err := opts.LookPath("nice"); err != nil {
		add("gate_nice", Fail, "gate_nice = %d but `nice` is not on PATH: install it or set gate_nice = 0 in .mill/config.toml", cfg.GateNice)
	} else {
		add("gate_nice", OK, "gate_nice = %d: gate commands run under %s -n %d", cfg.GateNice, p, cfg.GateNice)
	}

	// memory
	r.Checks = append(r.Checks, checkMemory(opts.Memory))

	// sleep on AC power, macOS only
	if c, ok := checkSleep(opts); ok {
		r.Checks = append(r.Checks, c)
	}

	// power: whether battery limits can be applied, from the battery_mode setting
	if !cfgOK {
		add("power", Skip, "needs a valid config")
	} else {
		r.Checks = append(r.Checks, checkPower(opts.Power, cfg))
	}

	// systemd user unit that keeps mill run up, Linux only
	if c, ok := checkSupervisor(opts); ok {
		r.Checks = append(r.Checks, c)
	}

	// gitignore
	if !initOK {
		add("gitignore", Skip, "needs mill init")
	} else if b, err := os.ReadFile(paths.GitIgnore); err != nil {
		add("gitignore", Warn, "read %s: %v; run `mill init` to create it", paths.GitIgnore, err)
	} else if missing := MissingGitignoreLines(string(b)); len(missing) > 0 {
		add("gitignore", Warn, "%s lacks %s; run `mill init` to add them", paths.GitIgnore, strings.Join(missing, ", "))
	} else {
		add("gitignore", OK, "%s has every required line", paths.GitIgnore)
	}

	// toolchain and ignored_paths, only when the config names commands or paths
	if cfgOK {
		for _, cmd := range cfg.DoctorCmds {
			if out, err := runDoctorCmd(ctx, cmd, paths.Root, opts.CmdTimeout, opts.CmdAfter); err != nil {
				add("toolchain", Fail, "%s in %s failed: %v; check that the command runs (and any tool environment such as env_allow variables)", cmd, paths.Root, err)
			} else {
				add("toolchain", OK, "%s: %s", cmd, out)
			}
		}
		if len(cfg.IgnoredPaths) > 0 {
			if missing, err := notIgnored(ctx, paths.Root, cfg.IgnoredPaths); err != nil {
				add("ignored_paths", Fail, "could not check whether git ignores %s: %v; check that git check-ignore runs in %s", strings.Join(cfg.IgnoredPaths, ", "), err, paths.Root)
			} else if len(missing) > 0 {
				add("ignored_paths", Warn, "git does not ignore %s: add them to .gitignore so they stay out of commits", strings.Join(missing, ", "))
			} else {
				add("ignored_paths", OK, "git ignores %s", strings.Join(cfg.IgnoredPaths, ", "))
			}
		}
	}

	// hooks
	hooks := []struct{ name, event, command string }{
		{"on_publish", "publish", cfg.OnPublish},
		{"on_update", "update", cfg.OnUpdate},
		{"on_event", "event", cfg.OnEvent},
	}
	if strings.TrimSpace(cfg.Status) != "" {
		hooks = append(hooks, struct{ name, event, command string }{"hook_status", "status", cfg.Status})
	}
	for _, h := range hooks {
		if !cfgOK {
			add(h.name, Skip, "needs a valid config")
			continue
		}
		program := hookProgram(h.command)
		if len(strings.Fields(h.command)) == 0 {
			add(h.name, Skip, "no hook configured")
		} else if program == "" {
			add(h.name, Fail, "hook %s: command %q has no program after its NAME=value assignments; name the program to run in .mill/config.toml", h.name, h.command)
		} else if !programFound(opts.LookPath, paths.Root, program) {
			add(h.name, Fail, "hook %s: program %s not found; fix the command in .mill/config.toml", h.name, program)
		} else if tail, err := hook.CheckEvent(ctx, cfg, paths.Root, h.command, h.event); err != nil {
			add(h.name, Fail, "hook %s: %v; fix the command in .mill/config.toml; output: %s", h.name, err, tail)
		} else if warnings := hookWarnings(tail); len(warnings) > 0 {
			add(h.name, Warn, "%q passed in check mode with warnings: %s", h.command, strings.Join(warnings, "; "))
		} else {
			add(h.name, OK, "%q passed in check mode", h.command)
		}
	}

	r.OK = true
	for _, c := range r.Checks {
		if c.Status == Fail {
			r.OK = false
		}
	}
	return r
}

// checkHost selects the host as a run would and, for the tmux host, reports the tmux
// version and the session worker windows will open in.
func checkHost(opts Options, cfg config.Config, root string) Check {
	c := Check{Name: "host", Status: Fail}
	bin := cfg.Host.TmuxBin
	if bin == "" {
		bin = "tmux"
	}
	if cfg.Host.Kind == "tmux" {
		if _, err := opts.LookPath(bin); err != nil {
			c.Detail = fmt.Sprintf("host.kind = tmux but the tmux binary %q was not found: install tmux (e.g. `brew install tmux` or your package manager), point host.tmux_bin at it, or set host.kind = \"auto\" in .mill/config.toml", bin)
			return c
		}
	}
	h, desc, err := host.Select(cfg.Host.Kind, host.Settings{
		TmuxBin: cfg.Host.TmuxBin, KeepFailed: cfg.Host.KeepFailed.Duration, RepoRoot: root,
		Workspace: cfg.Host.Workspace,
	}, opts.Getenv, opts.LookPath)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	if hd, ok := h.(*host.Herdr); ok {
		id, source, err := hd.ResolveWorkspace()
		switch {
		case err != nil:
			c.Status, c.Detail = Warn, fmt.Sprintf("%s: %v", desc, err)
		case id == "":
			c.Status, c.Detail = OK, desc+" (herdr's default workspace)"
		default:
			c.Status, c.Detail = OK, fmt.Sprintf("%s (workspace %s, from %s)", desc, id, source)
			c.HerdrWorkspace = id
		}
		return c
	}
	tm, ok := h.(*host.Tmux)
	if !ok {
		c.Status, c.Detail = OK, desc
		return c
	}

	out, err := opts.Output(tm.Bin, "-V")
	if err != nil {
		c.Detail = fmt.Sprintf("%s: `%s -V` failed: %v; fix the tmux install or set host.kind = \"exec\"", desc, tm.Bin, err)
		return c
	}
	version := strings.TrimSpace(out)
	if version == "" {
		c.Detail = fmt.Sprintf("%s: `%s -V` printed no version; fix the tmux install or set host.kind = \"exec\"", desc, tm.Bin)
		return c
	}
	session, err := tmuxSession(opts, tm.Bin, root)
	if err != nil {
		c.Detail = fmt.Sprintf("%s (%s): %v; unset TMUX or set host.kind = \"exec\"", desc, version, err)
		return c
	}
	c.Status, c.Detail = OK, fmt.Sprintf("%s (%s, session %s)", desc, version, session)
	c.TmuxVersion, c.TmuxSession = version, session
	return c
}

// tmuxSession is the session the tmux host will use: inside tmux the one of $TMUX_PANE,
// outside it the detached session named after the repository. It creates nothing.
func tmuxSession(opts Options, bin, root string) (string, error) {
	if opts.Getenv("TMUX") == "" {
		return host.TmuxSessionName(root), nil
	}
	args := []string{"display-message", "-p"}
	if pane := opts.Getenv("TMUX_PANE"); pane != "" {
		args = append(args, "-t", pane)
	}
	out, err := opts.Output(bin, append(args, "#{session_name}")...)
	if err != nil {
		return "", fmt.Errorf("find the current tmux session: %w", err)
	}
	name := strings.TrimSpace(out)
	if name == "" {
		return "", errors.New("tmux printed no name for the current session")
	}
	return name, nil
}

// runDoctorCmd runs cmd with `sh -c` in root, bounded by timeout, and returns the first
// line of its output with a letter or digit in it. after starts the timeout; nil means
// time.After.
func runDoctorCmd(ctx context.Context, command, root string, timeout time.Duration, after func(time.Duration) <-chan time.Time) (string, error) {
	var buf bytes.Buffer
	res := shellcmd.Run(ctx, shellcmd.Spec{Argv: shellcmd.Shell(command), Dir: root, Stdout: &buf, Stderr: &buf, Timeout: timeout, After: after})
	out := buf.Bytes()
	switch {
	case res.TimedOut:
		return "", fmt.Errorf("timed out after %s", timeout)
	case res.Err != nil:
		return "", fmt.Errorf("%w: %s", res.Err, lastLines(string(out), 5))
	case res.Canceled:
		return "", fmt.Errorf("canceled: %s", lastLines(string(out), 5))
	case res.ExitCode == -1:
		// shellcmd reports -1 for a command a signal ended (outside a timeout or cancel).
		return "", fmt.Errorf("killed by a signal: %s", lastLines(string(out), 5))
	case res.ExitCode != 0:
		return "", fmt.Errorf("exit status %d: %s", res.ExitCode, lastLines(string(out), 5))
	}
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); strings.IndexFunc(l, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
			return l, nil
		}
	}
	return "", errors.New("it printed nothing")
}

// lastLines returns the last n non-empty lines of s joined with " | ".
func lastLines(s string, n int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// notIgnored returns the entries of paths git does not ignore in root. A path ending in /
// is a directory: git is asked about a path under it.
func notIgnored(ctx context.Context, root string, paths []string) ([]string, error) {
	var missing []string
	for _, p := range paths {
		probe := p
		if strings.HasSuffix(p, "/") {
			probe = p + "mill-doctor-probe"
		}
		_, err := gitx.Run(ctx, root, "check-ignore", "-q", "--", probe)
		var exit *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &exit) && exit.ExitCode() == 1:
			missing = append(missing, p)
		default:
			return nil, err
		}
	}
	return missing, nil
}

var assignRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// hookProgram returns the program a hook command runs. Leading NAME=value words are
// skipped, and so is `env` with the NAME=value words after it. It returns "" when no
// program is left.
func hookProgram(command string) string {
	words := strings.Fields(command)
	i := 0
	for i < len(words) && assignRe.MatchString(words[i]) {
		i++
	}
	if i < len(words) && words[i] == "env" {
		i++
		for i < len(words) && assignRe.MatchString(words[i]) {
			i++
		}
	}
	if i == len(words) {
		return ""
	}
	return words[i]
}

// hookWarnings returns the lines of a hook check's output tail that contain "warning:",
// trimmed, in output order.
func hookWarnings(tail string) []string {
	var warnings []string
	for _, l := range strings.Split(tail, "\n") {
		if l = strings.TrimSpace(l); strings.Contains(l, "warning:") {
			warnings = append(warnings, l)
		}
	}
	return warnings
}

// programFound reports whether program is on PATH or is an executable file, with a
// relative path taken from root (where hooks run).
func programFound(lookPath func(string) (string, error), root, program string) bool {
	// A name with a slash is a path, which LookPath would resolve against doctor's own
	// directory instead of root.
	if !strings.Contains(program, "/") {
		if _, err := lookPath(program); err == nil {
			return true
		}
	}
	if !filepath.IsAbs(program) {
		program = filepath.Join(root, program)
	}
	info, err := os.Stat(program)
	return err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0
}

// GitignoreLines are the lines .mill/.gitignore must contain to keep machine-local state
// out of git. `mill init` and the gitignore check both use this one list.
var GitignoreLines = []string{"runs/", "mill.db", "mill.db-*", "run.lock", "backups/"}

// GitignoreText is the content `mill init` writes to a new .mill/.gitignore.
func GitignoreText() string {
	return "# machine-local mill state\n" + strings.Join(GitignoreLines, "\n") + "\n"
}

// MissingGitignoreLines returns the required lines absent from text, in required order.
func MissingGitignoreLines(text string) []string {
	have := map[string]bool{}
	for _, l := range strings.Split(text, "\n") {
		have[strings.TrimSpace(l)] = true
	}
	var missing []string
	for _, l := range GitignoreLines {
		if !have[l] {
			missing = append(missing, l)
		}
	}
	return missing
}

var gitVersionRe = regexp.MustCompile(`git version (\d+)\.(\d+)(?:\.(\d+))?`)

// ParseGitVersion extracts major.minor.patch from `git --version` output.
func ParseGitVersion(out string) ([3]int, error) {
	m := gitVersionRe.FindStringSubmatch(out)
	if m == nil {
		return [3]int{}, fmt.Errorf("cannot parse git version from %q", strings.TrimSpace(out))
	}
	var v [3]int
	for i := 0; i < 3; i++ {
		if m[i+1] != "" {
			v[i], _ = strconv.Atoi(m[i+1])
		}
	}
	return v, nil
}

func atLeast(v, min [3]int) bool {
	for i := 0; i < 3; i++ {
		if v[i] != min[i] {
			return v[i] > min[i]
		}
	}
	return true
}

func fmtVer(v [3]int) string { return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2]) }

// checkPower reports the power state the battery limits act on. With battery_mode off no
// state is read. With it on, a probe error fails the check: mill cannot tell whether the
// machine runs on battery, so the limits do not apply.
func checkPower(probe power.Probe, cfg config.Config) Check {
	c := Check{Name: "power", Status: OK}
	if !cfg.BatteryMode {
		c.Detail = "battery limits off"
		return c
	}
	st, err := probe.State()
	if err != nil {
		c.Status = Fail
		c.Detail = fmt.Sprintf("%v; battery limits are off until it can be read", err)
		return c
	}
	switch {
	case !st.OnBattery:
		c.Detail = "on power"
	case st.Level >= 0:
		c.Detail = fmt.Sprintf("on battery at %d%%", st.Level)
	default:
		c.Detail = "on battery"
	}
	return c
}
