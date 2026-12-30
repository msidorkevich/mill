// Package cli implements the mill command line.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/awake"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/detach"
	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/pgrun"
	"github.com/msidorkevich/mill/internal/power"
	"github.com/msidorkevich/mill/internal/profile"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// Version is set at build time: -ldflags "-X github.com/msidorkevich/mill/internal/cli.Version=v0.1.0".
var Version = "dev"

// Exit codes are stable (CL2).
const (
	ExitOK          = 0 // success
	ExitError       = 1 // the command failed
	ExitUsage       = 2 // bad command line
	ExitCheckFailed = 3 // a check reported failure (doctor)
	ExitNotVerified = 4 // the task ran but ended blocked or failed
	ExitSchemaNewer = 5 // the database was migrated by a newer mill; restart onto the new binary
)

// Env is what a command needs from the outside world. Tests pass their own.
type Env struct {
	Stdout io.Writer
	Stderr io.Writer
	Dir    string // working directory
	Home   string // user home; "" = os.UserHomeDir()
	// StorePath is the shared store's path; "" = project.StorePath(os.Getenv, Home, root).
	StorePath string
	// Doctor overrides doctor options (tool lookup) in tests; nil uses the real machine.
	Doctor *doctor.Options
	// Getenv reads the process environment (EDITOR, HERDR_*); nil = os.Getenv.
	Getenv func(string) string
	// LookPath finds programs on PATH (herdr); nil = exec.LookPath.
	LookPath func(string) (string, error)
	// TaskRunPoll is how often task run reads the store while a running scheduler works on
	// its task; 0 = 1s.
	TaskRunPoll time.Duration
	// Reach, when set, replaces the reachability probe of mill run (API hosts and git remote);
	// nil = the real probe.
	Reach func(ctx context.Context) error
	// EventsPoll is how often mill events --follow reads the store for new events; 0 = 1s.
	EventsPoll time.Duration
	// SchedulerPoll is how often mill run reads the store for new work; 0 =
	// scheduler.DefaultPollInterval.
	SchedulerPoll time.Duration
	// warned dedupes config warnings within one Run; set by Run.
	warned *warnedSet
	// schema stops the invocation when its database was migrated by a newer mill; set by Run.
	schema *schemaGuard
	// liveConfig, when set (by `mill run`), gives the run's current config: the keeper passes
	// of its watch phase use it instead of loading the file (openKeepProject).
	liveConfig func() config.Config
	// battery, set with liveConfig, applies the battery limits to it and holds new work below
	// battery_min_level.
	battery *batteryGuard
	// PowerProbe reads whether the machine runs on battery (battery_mode); nil = power.Real(),
	// or a machine on power inside a test binary, so no test depends on the machine's battery.
	PowerProbe power.Probe
	// KeepWait blocks for d or until ctx is done and reports whether the wait completed
	// (the watch of `mill run` between passes); nil = a real timer.
	KeepWait func(ctx context.Context, d time.Duration) bool
	// FetchSleep waits between the attempts of a failed fetch; nil = gitx.SleepContext.
	FetchSleep func(ctx context.Context, d time.Duration) error
	// MergeWait blocks for d or until ctx is done and reports whether the wait completed
	// (between the merge checks `mill run` makes on a timer); nil = a real timer.
	MergeWait func(ctx context.Context, d time.Duration) bool
	// mergeCheckLock, when set, is held by `mill run`'s merge timer around each merge check too,
	// so a test that holds it holds the checks; nil holds nothing more.
	mergeCheckLock sync.Locker
	// CIPollWait blocks for d or until ctx is done and reports whether the wait completed
	// (between the CI poll rounds `mill run` makes every merge_check_interval); nil = a real
	// timer, or inside a test binary a wait until ctx is done, so only a test that sets it polls
	// more than once.
	CIPollWait func(ctx context.Context, d time.Duration) bool
	// RunWatch lets `mill run` keep watching a goal it published until the goal lands
	// (watch_after_run). cmd/mill sets it; tests leave it false so their runs exit after the
	// summary, unless they test the watch.
	RunWatch bool
	// Now is the clock ages are measured with (the last merge check in `mill needs`); nil =
	// time.Now.
	Now func() time.Time
	// Starter starts the detached run of `mill run <goal> --retry-blocked`, with the arguments
	// of detach.Start; nil = detach.Start, or no detached run inside a test binary, so no test
	// starts a real process.
	Starter func(exe, dir string, args []string, logPath, origin string) (pid int, err error)
	// AwakeStart starts the caffeinate that holds `mill run`'s sleep assertion; nil = the real
	// program, or a process that does nothing inside a test binary, so no test starts one.
	AwakeStart awake.Starter
	// Terminal reports whether stdin and stdout are terminals; bare `mill` opens the dashboard
	// only then. nil = both os.Stdin and os.Stdout are character devices.
	Terminal func() bool
	// StaleWait blocks for d or until ctx is done and reports whether the wait completed
	// (between the checks `mill run` makes for a replaced mill binary or unknown config keys,
	// every minute); nil = a real timer, or inside a test binary a wait until ctx is done.
	StaleWait func(ctx context.Context, d time.Duration) bool
	// StallWait blocks for d or until ctx is done and reports whether the wait completed
	// (between the checks `mill run` makes for a run without output, every minute); nil = a
	// real timer, or inside a test binary a wait until ctx is done.
	StallWait func(ctx context.Context, d time.Duration) bool
	// Executable returns the path of the mill binary a run watches for a replacement; nil =
	// os.Executable.
	Executable func() (string, error)
}

// terminal reports through env.Terminal or, when nil, whether os.Stdin and os.Stdout are
// both terminals.
func (env Env) terminal() bool {
	if env.Terminal != nil {
		return env.Terminal()
	}
	return isTerminal(os.Stdin) && isTerminal(os.Stdout)
}

// powerProbe returns env.PowerProbe or, when nil, the machine's real probe. A test binary
// gets a machine on power instead, so tests that inject no probe never see the battery.
func (env Env) powerProbe() power.Probe {
	if env.PowerProbe != nil {
		return env.PowerProbe
	}
	if testing.Testing() {
		return power.Fake{St: power.State{Level: -1}}
	}
	return power.Real()
}

// starter returns env.Starter or, when nil, detach.Start. A test binary gets nil instead: its
// os.Executable is the test binary, which must not be started as mill.
func (env Env) starter() func(exe, dir string, args []string, logPath, origin string) (int, error) {
	if env.Starter != nil {
		return env.Starter
	}
	if testing.Testing() {
		return nil
	}
	return detach.Start
}

// getenv returns the value of the environment variable key through env.Getenv.
func (env Env) getenv(key string) string {
	if env.Getenv == nil {
		return os.Getenv(key)
	}
	return env.Getenv(key)
}

// lookPath finds file on PATH through env.LookPath.
func (env Env) lookPath(file string) (string, error) {
	if env.LookPath == nil {
		return exec.LookPath(file)
	}
	return env.LookPath(file)
}

// now returns the time through env.Now.
func (env Env) now() time.Time {
	if env.Now == nil {
		return time.Now()
	}
	return env.Now()
}

// taskRunPoll is env.TaskRunPoll or its default.
func (env Env) taskRunPoll() time.Duration {
	if env.TaskRunPoll <= 0 {
		return time.Second
	}
	return env.TaskRunPoll
}

// eventsPoll is env.EventsPoll or its default.
func (env Env) eventsPoll() time.Duration {
	if env.EventsPoll <= 0 {
		return time.Second
	}
	return env.EventsPoll
}

// keepWait waits through env.KeepWait or, when nil, a real timer.
func (env Env) keepWait(ctx context.Context, d time.Duration) bool {
	if env.KeepWait != nil {
		return env.KeepWait(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// mergeWait waits through env.MergeWait or, when nil, a real timer.
func (env Env) mergeWait(ctx context.Context, d time.Duration) bool {
	if env.MergeWait != nil {
		return env.MergeWait(ctx, d)
	}
	return mergewatch.Wait(ctx, d)
}

// ciPollWait waits through env.CIPollWait or, when nil, a real timer; inside a test binary
// it waits until ctx is done.
func (env Env) ciPollWait(ctx context.Context, d time.Duration) bool {
	if env.CIPollWait != nil {
		return env.CIPollWait(ctx, d)
	}
	if testing.Testing() {
		<-ctx.Done()
		return false
	}
	return mergewatch.Wait(ctx, d)
}

// staleWait waits through env.StaleWait or, when nil, a real timer; inside a test binary it
// waits until ctx is done.
func (env Env) staleWait(ctx context.Context, d time.Duration) bool {
	if env.StaleWait != nil {
		return env.StaleWait(ctx, d)
	}
	if testing.Testing() {
		<-ctx.Done()
		return false
	}
	return mergewatch.Wait(ctx, d)
}

// stallWait waits through env.StallWait or, when nil, a real timer; inside a test binary it
// waits until ctx is done.
func (env Env) stallWait(ctx context.Context, d time.Duration) bool {
	if env.StallWait != nil {
		return env.StallWait(ctx, d)
	}
	if testing.Testing() {
		<-ctx.Done()
		return false
	}
	return mergewatch.Wait(ctx, d)
}

// executable returns env.Executable() or, when nil, os.Executable().
func (env Env) executable() (string, error) {
	if env.Executable != nil {
		return env.Executable()
	}
	return os.Executable()
}

type command struct {
	name    string
	summary string
	run     func(ctx context.Context, env Env, args []string) int
}

var commands []command

func init() {
	commands = []command{
		{"init", "set up .mill/ in the current git repository", runInit},
		{"doctor", "check the machine and repository (--json)", runDoctor},
		{"task", "run or show a single task (run, show)", runTask},
		{"plan", "create, review and approve a plan (show, edit, approve)", runPlan},
		{"goal", "list or show goals (list, show)", runGoal},
		{"run", "run every approved goal and queued task as the repository's scheduler, or one goal (--retry-blocked)", runRun},
		{"review", "list tasks awaiting review; show, changes, reject, approve (--goal)", runReview},
		{"needs", "list what waits for you: plans and tasks to approve, sent-back, blocked or failed tasks, merges (--goal, --json)", runNeeds},
		{"events", "print the event log as mill/event@1 JSON lines (--follow, --since, --goal, --task, --all)", runEvents},
		{"sync", "detect merged reviews, mark them landed, restack and re-publish children (--json)", runSync},
		{"keep", "keep branches mergeable: sync, rebase, fix, re-publish, combined check (--combined, --json)", runKeep},
		{"hook", "re-run a publish hook for a published task (run --event)", runHook},
		{"clean", "remove worktrees and branches of landed tasks (--remote, --dry-run)", runClean},
		{"gc", "remove old run logs and gate results (--dry-run, --json)", runGC},
		{"watch", "show running agents, live spend and their latest action (--once, --interval)", runWatch},
		{"stats", "report first-pass rate, attempts and cost by size, complexity and model (models, --json)", runStats},
		{"backup", "copy .mill/mill.db to .mill/backups (keeps the newest 5)", runBackup},
		{"import", "merge this repository's legacy .mill/mill.db into the shared store (backs it up first)", runImport},
		{"tui", "interactive terminal UI", runTUI},
		{"version", "print the mill version", runVersion},
		{"help", "show this help", func(_ context.Context, env Env, _ []string) int {
			usage(env.Stdout)
			return ExitOK
		}},
	}
}

// Run executes the command line args (without the program name) and returns an exit code.
// Each call answers repeated git lookups (work tree root, common dir, remote URLs, identity)
// from a cache of its own, unless ctx already carries one or opts out with gitx.WithoutCache.
func Run(ctx context.Context, env Env, args []string) int {
	if len(args) > 0 && args[0] == pgrunCommand {
		return runPgrun(env, args[1:])
	}
	if gitx.CacheFrom(ctx) == nil {
		ctx = gitx.WithCache(ctx, gitx.NewCache()) // no-op when ctx opted out
	}
	if env.warned == nil {
		env.warned = &warnedSet{}
	}
	if env.schema == nil {
		env.schema = &schemaGuard{}
	}
	if env.schema.cancel != nil {
		// A nested Run: the outer one stops on a newer schema.
		return dispatch(ctx, env, args)
	}
	ctx, env.schema.cancel = context.WithCancelCause(ctx)
	defer env.schema.cancel(nil)
	stderr := &schemaNewerWriter{w: env.Stderr}
	env.Stderr = stderr
	code := dispatch(ctx, env, args)
	err := env.schema.openErr()
	if err == nil && errors.Is(context.Cause(ctx), store.ErrSchemaNewer) {
		err = context.Cause(ctx)
	}
	if err == nil {
		return code
	}
	if !stderr.printed(err.Error()) {
		fmt.Fprintf(stderr, "mill: %s\n", err.Error())
	}
	return ExitSchemaNewer
}

// dispatch runs the command named by args[0], or the bare-mill behaviour without args.
func dispatch(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 {
		if env.terminal() {
			return runTUI(ctx, env, nil)
		}
		usage(env.Stderr)
		return ExitUsage
	}
	for _, c := range commands {
		if c.name == args[0] {
			// A command that can change state delivers the pending on_event events before
			// mill exits.
			return deliverAfter(ctx, env, args, c.run(ctx, env, args[1:]))
		}
	}
	if args[0] == "-h" || args[0] == "--help" {
		usage(env.Stdout)
		return ExitOK
	}
	fmt.Fprintf(env.Stderr, "mill: unknown command %q\n\n", args[0])
	usage(env.Stderr)
	return ExitUsage
}

// schemaGuard is one invocation's stop for a database migrated by a newer mill: it holds the
// cancel of the command's context, the stores openStore opened (so long-running commands can
// check their schema) and the newer-schema error openStore saw.
type schemaGuard struct {
	cancel context.CancelCauseFunc

	mu     sync.Mutex
	stores []*store.Store
	err    error
}

// stopNewerSchema cancels the command's context with err as the cause, so Run exits with
// ExitSchemaNewer and err's message.
func (g *schemaGuard) stopNewerSchema(err *store.SchemaNewerError) {
	g.cancel(err)
}

// opened records a store openStore opened; a nil guard (openStore outside Run) records nothing.
func (g *schemaGuard) opened(s *store.Store) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stores = append(g.stores, s)
}

// openedStores returns the stores openStore opened in this invocation.
func (g *schemaGuard) openedStores() []*store.Store {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.stores)
}

// recordOpenErr records err, an error from opening a store, when it is store.ErrSchemaNewer;
// the first one wins.
func (g *schemaGuard) recordOpenErr(err error) {
	if g == nil || !errors.Is(err, store.ErrSchemaNewer) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.err == nil {
		g.err = err
	}
}

// openErr returns the store.ErrSchemaNewer error openStore saw, or nil.
func (g *schemaGuard) openErr() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.err
}

// schemaNewerWriter passes writes to w and remembers what was written that names a newer
// schema, so Run prints the newer-schema message only when the command has not.
type schemaNewerWriter struct {
	w io.Writer

	mu   sync.Mutex
	seen []string
}

func (s *schemaNewerWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), store.ErrSchemaNewer.Error()) {
		s.mu.Lock()
		s.seen = append(s.seen, string(p))
		s.mu.Unlock()
	}
	return s.w.Write(p)
}

// printed reports whether a write carried msg.
func (s *schemaNewerWriter) printed(msg string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.seen {
		if strings.Contains(w, msg) {
			return true
		}
	}
	return false
}

// pgrunCommand is the hidden helper that runs a command as the leader of a new process
// group. It is absent from commands so usage never lists it.
const pgrunCommand = "__pgrun"

// runPgrun replaces the process with the command in args as a new process group leader. It
// opens no repository, config or database. It returns only when the exec fails: 127 for a
// missing command, 126 otherwise.
func runPgrun(env Env, args []string) int {
	err := pgrun.Exec(args)
	if err == nil {
		return ExitOK
	}
	fmt.Fprintf(env.Stderr, "mill %s: %v\n", pgrunCommand, err)
	if errors.Is(err, pgrun.ErrNotFound) {
		return 127
	}
	return 126
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "Usage: mill <command> [flags]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	for _, c := range commands {
		fmt.Fprintf(w, "  %-8s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Exit codes: 0 ok, 1 error, 2 usage error, 3 check failed, 4 task or goal not verified, 5 database migrated by a newer mill (restart onto the new binary).")
}

func newFlags(env Env, name string) *flag.FlagSet {
	fs := flag.NewFlagSet("mill "+name, flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	return fs
}

var flagErrHelp = flag.ErrHelp

// parse handles -h (exit 0) and bad flags (exit 2). ok=false means return code.
func parse(fs *flag.FlagSet, args []string) (code int, ok bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK, false
		}
		return ExitUsage, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "%s: unexpected arguments: %s\n", fs.Name(), strings.Join(fs.Args(), " "))
		return ExitUsage, false
	}
	return 0, true
}

func runVersion(_ context.Context, env Env, args []string) int {
	fs := newFlags(env, "version")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fmt.Fprintf(env.Stdout, "mill %s\n", Version)
	return ExitOK
}

func runInit(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "init")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	root, err := project.GitRootContext(ctx, env.Dir)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	p := project.PathsAt(root)
	if err := os.MkdirAll(p.Runs, 0o755); err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}

	branch, branchErr := currentBranch(ctx, root)
	detected := branchErr == nil
	if !detected {
		branch = "main"
	}
	cfgText := config.RenderDefaultTOML(branch)
	prof, err := profile.Detect(root)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	if prof != "" {
		if cfgText, err = withProfile(cfgText, prof); err != nil {
			fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
			return ExitError
		}
	}
	cfgState, err := writeIfMissing(p.Config, cfgText)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	cfg, err := loadConfig(env, p.Config)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: existing %s is invalid: %v\n", p.Config, err)
		return ExitError
	}
	ignState, err := syncGitignore(p.GitIgnore)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}

	s, err := openStore(ctx, env, p, cfg)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	defer s.Close()
	dbPath, err := storePath(env, root)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	if _, err := s.AppendEvent(ctx, "init", "", "", map[string]string{"version": Version}); err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	if _, err := s.RepoID(ctx, root); err != nil {
		fmt.Fprintf(env.Stderr, "mill init: %v\n", err)
		return ExitError
	}
	v, err := s.SchemaVersion(ctx)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill init: read the schema version of %s: %v\n", dbPath, err)
		return ExitError
	}

	fmt.Fprintf(env.Stdout, "Initialized mill in %s\n", p.MillDir)
	fmt.Fprintf(env.Stdout, "  config.toml  %s\n", cfgState)
	fmt.Fprintf(env.Stdout, "  base branch  %s\n", cfg.BaseBranch)
	if cfgState == "created" {
		switch prof {
		case "go":
			fmt.Fprintf(env.Stdout, "  profile      go (detected from go.mod)\n")
		case "gradle":
			fmt.Fprintf(env.Stdout, "  profile      gradle (detected from gradlew and a Gradle build file)\n")
		default:
			fmt.Fprintf(env.Stdout, "  profile      none (no go.mod or Gradle build detected; no toolchain keys written)\n")
		}
	}
	if !detected && cfgState == "created" {
		fmt.Fprintf(env.Stdout, "  could not read the current branch (%v); wrote base_branch = \"main\". Check base_branch in .mill/config.toml.\n", branchErr)
	}
	fmt.Fprintf(env.Stdout, "  .gitignore   %s\n", ignState)
	fmt.Fprintf(env.Stdout, "  store        %s (schema v%d)\n", dbPath, v)
	fmt.Fprintf(env.Stdout, "  runs/        ready\n")
	fmt.Fprintln(env.Stdout)
	if strings.TrimSpace(cfg.CheckCmd) != "" {
		fmt.Fprintln(env.Stdout, "Next: review check_cmd in .mill/config.toml, commit .mill/config.toml and .mill/.gitignore, then run `mill doctor`.")
	} else {
		fmt.Fprintln(env.Stdout, "Next: set check_cmd in .mill/config.toml, commit .mill/config.toml and .mill/.gitignore, then run `mill doctor`.")
	}
	return ExitOK
}

// profileKey matches a line that sets a top-level key, capturing the key.
var profileKey = regexp.MustCompile(`^([A-Za-z0-9_-]+)\s*=`)

// withProfile writes the keys of the named built-in profile into the rendered default config,
// under a comment naming the profile, before the first table header. A key the default text
// already sets has its default line replaced by a pointer to the profile, so no key is set
// twice; the default text's comments are kept.
func withProfile(text, name string) (string, error) {
	keysText, err := profile.Text(name)
	if err != nil {
		return "", err
	}
	keys := map[string]bool{}
	for _, l := range strings.Split(keysText, "\n") {
		if m := profileKey.FindStringSubmatch(l); m != nil {
			keys[m[1]] = true
		}
	}
	lines := strings.Split(text, "\n")
	header := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "[") {
			header = i
			break
		}
		if m := profileKey.FindStringSubmatch(l); m != nil && keys[m[1]] {
			lines[i] = fmt.Sprintf("# %s: set by the toolchain profile below", m[1])
		}
	}
	if header < 0 {
		return "", errors.New("the default config has no table header to write the profile keys before; this is a mill bug, copy the profile keys into .mill/config.toml by hand")
	}
	block := fmt.Sprintf("# Toolchain profile: %s (built-in; edit or delete these keys)\n%s\n", name, strings.TrimRight(keysText, "\n"))
	out := append(slices.Clone(lines[:header]), strings.Split(block, "\n")...)
	return strings.Join(append(out, lines[header:]...), "\n"), nil
}

// currentBranch returns the branch HEAD points to; it works before the first commit.
// It fails on a detached HEAD.
func currentBranch(ctx context.Context, root string) (string, error) {
	out, err := gitx.Command(ctx, "-C", root, "symbolic-ref", "--short", "HEAD").Output()
	if err != nil {
		return "", fmt.Errorf("HEAD is detached or unreadable: %w", err)
	}
	b := strings.TrimSpace(string(out))
	if b == "" {
		return "", errors.New("git reported an empty branch name")
	}
	return b, nil
}

// writeIfMissing creates path with text unless it exists. It never overwrites.
func writeIfMissing(path, text string) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return "kept (already exists)", nil
	}
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(text); err != nil {
		f.Close()
		return "", err
	}
	return "created", f.Close()
}

// syncGitignore creates path with the required lines, or appends the ones an existing file
// lacks. Existing lines and their order are kept.
func syncGitignore(path string) (string, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return writeIfMissing(path, doctor.GitignoreText())
	}
	if err != nil {
		return "", err
	}
	missing := doctor.MissingGitignoreLines(string(b))
	if len(missing) == 0 {
		return "kept (already exists)", nil
	}
	add := strings.Join(missing, "\n") + "\n"
	if len(b) > 0 && b[len(b)-1] != '\n' {
		add = "\n" + add
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.WriteString(add); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return "updated (added: " + strings.Join(missing, ", ") + ")", nil
}

func runDoctor(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "doctor")
	asJSON := fs.Bool("json", false, "print the report as one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	var opts doctor.Options
	if env.Doctor != nil {
		opts = *env.Doctor
	}
	opts.Dir = env.Dir
	if opts.Power == nil {
		opts.Power = env.powerProbe()
	}
	r := doctor.Run(ctx, opts)

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(doctorDoc{schemaDoctor, r}); err != nil {
			fmt.Fprintf(env.Stderr, "mill doctor: %v\n", err)
			return ExitError
		}
	} else {
		marks := map[doctor.Status]string{doctor.OK: "ok  ", doctor.Warn: "warn", doctor.Fail: "FAIL", doctor.Skip: "skip"}
		for _, c := range r.Checks {
			fmt.Fprintf(env.Stdout, "%s  %-9s %s\n", marks[c.Status], c.Name, c.Detail)
		}
	}
	if !r.OK {
		return ExitCheckFailed
	}
	return ExitOK
}
