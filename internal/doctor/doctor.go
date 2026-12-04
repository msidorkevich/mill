// Package doctor checks that the machine and the repository are ready for mill.
// It spends no tokens: agent CLIs are only located and asked for local facts (their version
// and, for opencode, its credentials and models); no model is run.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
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
}

// Report is the result of all checks.
type Report struct {
	Checks []Check `json:"checks"`
	OK     bool    `json:"ok"` // false if any check failed
}

// MinGit is the oldest git mill supports (merge-tree --write-tree, GT1).
var MinGit = [3]int{2, 38, 0}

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
	// GradleTimeout bounds `./gradlew --version`; zero means DefaultGradleTimeout.
	GradleTimeout time.Duration
}

// DefaultGradleTimeout bounds `./gradlew --version`, which may first download the Gradle
// distribution the wrapper names.
const DefaultGradleTimeout = 3 * time.Minute

func (o *Options) defaults() {
	if o.GitBin == nil {
		o.GitBin = gitx.Bin
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Output == nil {
		o.Output = func(name string, args ...string) (string, error) {
			out, err := exec.Command(name, args...).Output()
			return string(out), err
		}
	}
	if o.CombinedOutput == nil {
		o.CombinedOutput = func(name string, args ...string) (string, error) {
			out, err := exec.Command(name, args...).CombinedOutput()
			return string(out), err
		}
	}
	if o.Getenv == nil {
		o.Getenv = os.Getenv
	}
	if o.GradleTimeout <= 0 {
		o.GradleTimeout = DefaultGradleTimeout
	}
	if o.OutputEnv == nil {
		o.OutputEnv = func(env []string, name string, args ...string) (string, error) {
			cmd := exec.Command(name, args...)
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.Output()
			return string(out), err
		}
	}
}

// Run performs every check. Later checks are skipped when the ones they depend on fail.
func Run(ctx context.Context, opts Options) Report {
	opts.defaults()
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
		}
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

	// database
	if !initOK {
		add("database", Skip, "needs mill init")
	} else if _, err := os.Stat(paths.DB); err != nil {
		add("database", Fail, "%s missing (run `mill init`)", paths.DB)
	} else if s, err := store.Open(ctx, paths.DB, store.Options{}); err != nil {
		add("database", Fail, "%v", err)
	} else {
		v, verr := s.SchemaVersion(ctx)
		mode, merr := s.JournalMode(ctx)
		s.Close()
		switch {
		case verr != nil || merr != nil:
			add("database", Fail, "read database state: %v", errors.Join(verr, merr))
		case mode != "wal":
			add("database", Fail, "journal mode is %q, want wal", mode)
		default:
			add("database", OK, "schema v%d, %s mode", v, mode)
		}
	}

	// runner
	if !cfgOK {
		add("runner", Skip, "needs a valid config")
	} else {
		switch cfg.Runner.Kind {
		case "claude":
			if _, err := opts.LookPath("claude"); err != nil {
				add("runner", Fail, "runner.kind = claude but `claude` is not on PATH")
			} else if out, err := opts.Output("claude", "--version"); err != nil {
				add("runner", Fail, "claude --version failed: %v", err)
			} else {
				add("runner", OK, "claude %s (login not checked: that would spend tokens)", strings.TrimSpace(out))
			}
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

	// gradle, only for a repository with a gradlew or Gradle build files
	if repoOK {
		if c, ok := checkGradle(ctx, opts, paths.Root); ok {
			r.Checks = append(r.Checks, c)
		}
	}

	// hooks
	hooks := []struct{ name, event, command string }{
		{"on_publish", "publish", cfg.OnPublish},
		{"on_update", "update", cfg.OnUpdate},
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
	}, opts.Getenv, opts.LookPath)
	if err != nil {
		c.Detail = err.Error()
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

// GradleIgnoredDirs are the Gradle build output directories a Gradle project must keep
// out of git.
var GradleIgnoredDirs = []string{"build/", ".gradle/"}

// checkGradle runs `./gradlew --version` in root when root has a gradlew, and for a Gradle
// project warns about each of GradleIgnoredDirs git does not ignore. ok is false when root
// has neither a gradlew nor Gradle build files: the check does not apply.
func checkGradle(ctx context.Context, opts Options, root string) (c Check, ok bool) {
	c = Check{Name: "gradle"}
	wrapper := filepath.Join(root, "gradlew")
	_, err := os.Stat(wrapper)
	hasWrapper := err == nil
	if !hasWrapper && !isGradleProject(root) {
		return c, false
	}
	var details []string
	if hasWrapper {
		version, err := gradleVersion(ctx, wrapper, root, opts.GradleTimeout)
		if err != nil {
			c.Status = Fail
			details = append(details, fmt.Sprintf("./gradlew --version in %s failed: %v; check that JAVA_HOME points at a JDK the build supports and that ./gradlew runs", root, err))
		} else {
			c.Status = OK
			details = append(details, version)
		}
	} else {
		c.Status = OK
		details = append(details, "Gradle project without gradlew: gate commands use the gradle on PATH")
	}
	missing, err := gradleNotIgnored(ctx, root)
	switch {
	case err != nil:
		c.Status = Fail
		details = append(details, fmt.Sprintf("could not check whether git ignores %s: %v", strings.Join(GradleIgnoredDirs, " and "), err))
	case len(missing) > 0:
		if c.Status != Fail {
			c.Status = Warn
		}
		details = append(details, fmt.Sprintf("git does not ignore %s: add them to .gitignore so build outputs stay out of commits, the owns check and gate reuse", strings.Join(missing, ", ")))
	}
	c.Detail = strings.Join(details, "; ")
	return c, true
}

// isGradleProject reports whether root holds a Gradle wrapper or Gradle build files.
func isGradleProject(root string) bool {
	for _, name := range []string{"gradlew", "settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			return true
		}
	}
	return false
}

// gradleVersion runs wrapper (root's gradlew) with --version in root and returns its "Gradle <version>" line,
// or else its first line with text in it.
func gradleVersion(ctx context.Context, wrapper, root string, timeout time.Duration) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, wrapper, "--version")
	cmd.Dir = root
	// gradlew may leave a child holding the output pipe; do not wait on it forever.
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("timed out after %s", timeout)
	}
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, lastLines(string(out), 5))
	}
	first := ""
	for _, l := range strings.Split(string(out), "\n") {
		l = strings.TrimSpace(l)
		if strings.HasPrefix(l, "Gradle ") {
			return l, nil
		}
		if first == "" && strings.Trim(l, "-") != "" {
			first = l
		}
	}
	if first == "" {
		return "", errors.New("it printed no version")
	}
	return first, nil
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

// gradleNotIgnored returns the entries of GradleIgnoredDirs git does not ignore in root,
// asking `git check-ignore` about a path under each.
func gradleNotIgnored(ctx context.Context, root string) ([]string, error) {
	var missing []string
	for _, dir := range GradleIgnoredDirs {
		_, err := gitx.Run(ctx, root, "check-ignore", "-q", "--", dir+"mill-doctor-probe")
		var exit *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &exit) && exit.ExitCode() == 1:
			missing = append(missing, dir)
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
var GitignoreLines = []string{"runs/", "mill.db", "mill.db-*", "run.lock"}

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
