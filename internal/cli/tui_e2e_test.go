//go:build e2e

package cli

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
	"github.com/msidorkevich/mill/internal/tui"
)

// tuiPlan is testdata/tui/plan.json, embedded at build time.
//
//go:embed testdata/tui/plan.json
var tuiPlan string

// tuiTasks are the tasks of testdata/tui/plan.json: app depends on lib.
var tuiTasks = []string{"g1/lib", "g1/app"}

// inProcRunner is the TUI's CommandRunner for tests: it runs each mill command in-process
// through Run with the test's Env instead of spawning the mill binary.
type inProcRunner struct {
	env    Env
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup // every Capture and Start still running
	// detached holds each StartDetached command, by its space-joined args.
	detached map[string]sweDetached
}

// sweDetached is a command started by StartDetached: code receives its exit code, and exited
// is closed when the goroutine running it returns.
type sweDetached struct {
	code   chan int
	exited chan struct{}
}

func newInProcRunner(t *testing.T, env Env) *inProcRunner {
	ctx, cancel := context.WithCancel(context.Background())
	r := &inProcRunner{env: env, ctx: ctx, cancel: cancel, detached: map[string]sweDetached{}}
	// Stop and wait for started commands before the temp dirs are removed.
	t.Cleanup(func() {
		r.mu.Lock()
		r.closed = true
		r.mu.Unlock()
		r.cancel()
		r.wg.Wait()
	})
	return r
}

// begin registers a command; it fails once the test is cleaning up.
func (r *inProcRunner) begin(args []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return fmt.Errorf("mill %s: the test is over", strings.Join(args, " "))
	}
	r.wg.Add(1)
	return nil
}

// envIn returns the runner's Env with the command's working directory: dir, or the start
// repository when it is "".
func (r *inProcRunner) envIn(dir string) Env {
	env := r.env
	if dir != "" {
		env.Dir = dir
	}
	return env
}

func (r *inProcRunner) Capture(ctx context.Context, dir string, args []string) (string, string, int, error) {
	if err := r.begin(args); err != nil {
		return "", "", -1, err
	}
	defer r.wg.Done()
	ctx, cancel := context.WithCancel(ctx)
	defer context.AfterFunc(r.ctx, cancel)()
	var out, errb bytes.Buffer
	env := r.envIn(dir)
	env.Stdout, env.Stderr = &out, &errb
	code := Run(ctx, env, args)
	return out.String(), errb.String(), code, nil
}

func (r *inProcRunner) Start(dir string, args []string, out io.Writer) (tui.Proc, error) {
	if err := r.begin(args); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(r.ctx)
	p := &inProcProc{args: append([]string(nil), args...), cancel: cancel, done: make(chan struct{})}
	env := r.envIn(dir)
	env.Stdout, env.Stderr = out, out
	go func() {
		defer r.wg.Done()
		defer cancel()
		p.code = Run(ctx, env, args)
		close(p.done)
	}()
	return p, nil
}

// StartDetached runs the command in-process like Start, appending its output to logPath. Only
// the test's cleanup stops it; waitDetached waits for its exit.
func (r *inProcRunner) StartDetached(dir string, args []string, logPath, _ string) (int, <-chan tui.DetachedExit, error) {
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		return 0, nil, err
	}
	log, err := os.OpenFile(logPath, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return 0, nil, err
	}
	if err := r.begin(args); err != nil {
		log.Close()
		return 0, nil, err
	}
	det := sweDetached{code: make(chan int, 1), exited: make(chan struct{})}
	r.mu.Lock()
	r.detached[strings.Join(args, " ")] = det
	r.mu.Unlock()
	env := r.envIn(dir)
	env.Stdout, env.Stderr = log, log
	go func() {
		defer r.wg.Done()
		defer close(det.exited)
		code := Run(r.ctx, env, args)
		if err := log.Close(); err != nil {
			code = -1
		}
		det.code <- code
	}()
	return os.Getpid(), make(chan tui.DetachedExit), nil
}

// waitDetached waits for the detached command with args to exit and returns its exit code.
func (r *inProcRunner) waitDetached(t *testing.T, args ...string) int {
	t.Helper()
	det := r.sweDetachedOf(t, args)
	return testenv.ReceiveUntil(t, "the exit code of mill "+strings.Join(args, " "), det.code, sweDetachedEnd(det, args))
}

// sweDetachedOf returns the detached command with args, failing the test if it was never started.
func (r *inProcRunner) sweDetachedOf(t *testing.T, args []string) sweDetached {
	t.Helper()
	r.mu.Lock()
	det, ok := r.detached[strings.Join(args, " ")]
	r.mu.Unlock()
	if !ok {
		t.Fatalf("mill %s was never started detached", strings.Join(args, " "))
	}
	return det
}

// sweDetachedEnd is the End of the goroutine running the detached command det with args.
func sweDetachedEnd(det sweDetached, args []string) testenv.End {
	return testenv.End{What: "the detached mill " + strings.Join(args, " ") + " returned", C: det.exited}
}

// sweDetachedEndOf is the End of the detached command with args, which must have been started.
func (r *inProcRunner) sweDetachedEndOf(t *testing.T, args ...string) testenv.End {
	t.Helper()
	return sweDetachedEnd(r.sweDetachedOf(t, args), args)
}

// inProcProc is a command started by inProcRunner; Interrupt cancels its context.
type inProcProc struct {
	args   []string
	cancel context.CancelFunc
	done   chan struct{}
	code   int
}

func (p *inProcProc) Interrupt() error { p.cancel(); return nil }
func (p *inProcProc) Wait() (int, error) {
	<-p.done
	return p.code, nil
}
func (p *inProcProc) Args() []string { return p.args }

// tuiDriver owns a TUI model and plays the Bubble Tea loop: commands run in goroutines and
// their messages are fed back to Update on the test goroutine.
type tuiDriver struct {
	t    *testing.T
	m    *tui.Model
	r    *inProcRunner
	root string // the start repository
	msgs chan tea.Msg
	done chan struct{}
}

// newTUIDriver drives a TUI over the repo in env.Dir; its commands run with env.
func newTUIDriver(t *testing.T, env Env) *tuiDriver {
	t.Helper()
	root := env.Dir
	if env.Home == "" {
		env.Home = t.TempDir()
	}
	// A mill run or task run started from the TUI polls in milliseconds, not seconds.
	if env.SchedulerPoll == 0 {
		env.SchedulerPoll = groupBPoll
	}
	if env.TaskRunPoll == 0 {
		env.TaskRunPoll = groupBPoll
	}
	d := &tuiDriver{t: t, root: root, msgs: make(chan tea.Msg, 64), done: make(chan struct{})}
	s := openTestStore(t, root)
	r := newInProcRunner(t, env)
	d.r = r
	t.Cleanup(func() { close(d.done) })
	d.m = tui.New(tui.Options{
		Store: s, Paths: project.PathsAt(root), Runner: r,
		Getenv: env.getenv, LookPath: env.lookPath,
		PollInterval: 10 * time.Millisecond,
		// As runTUI wires it: every repository's config, the run locks probed on every refresh.
		Needs: tuiNeeds(s),
	})
	// Tall enough that the output panel (a quarter of the height) keeps every line.
	d.send(tea.WindowSizeMsg{Width: 400, Height: 800})
	d.exec(d.m.Init())
	return d
}

func (d *tuiDriver) exec(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	go func() {
		msg := cmd()
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				d.exec(c)
			}
			return
		}
		if msg == nil {
			return
		}
		select {
		case d.msgs <- msg:
		case <-d.done:
		}
	}()
}

func (d *tuiDriver) send(msg tea.Msg) {
	_, cmd := d.m.Update(msg)
	d.exec(cmd)
}

// keys presses s as typed runes.
func (d *tuiDriver) keys(s string) {
	d.send(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)})
}

func (d *tuiDriver) press(k tea.KeyType) { d.send(tea.KeyMsg{Type: k}) }

// waitFor feeds messages to the model (the poll ticks among them) until cond holds for the
// screen, failing only when the test binary is about to reach its deadline.
func (d *tuiDriver) waitFor(what string, cond func(screen string) bool) string {
	d.t.Helper()
	return d.sweWaitForUntil(what, cond, testenv.End{})
}

// sweWaitForUntil is waitFor that also fails at once when end.C is closed and cond still does
// not hold once the messages already queued are fed. A zero End never ends.
func (d *tuiDriver) sweWaitForUntil(what string, cond func(screen string) bool, end testenv.End) string {
	d.t.Helper()
	deadline := time.NewTimer(testenv.HangLimit(d.t))
	defer deadline.Stop()
	for {
		if screen := d.m.View(); cond(screen) {
			return screen
		}
		select {
		case msg := <-d.msgs:
			d.send(msg)
		case <-end.C:
			// The producer may have made cond true just before it ended, with the messages
			// showing it still queued.
			for {
				if screen := d.m.View(); cond(screen) {
					return screen
				}
				select {
				case msg := <-d.msgs:
					d.send(msg)
					continue
				default:
				}
				break
			}
			d.t.Fatalf("%s while waiting for %s; it can no longer happen; screen:\n%s", end.What, what, d.m.View())
		case <-deadline.C:
			if screen := d.m.View(); cond(screen) { // the process may not have run for the whole limit
				return screen
			}
			d.t.Fatalf("timed out waiting for %s; screen:\n%s", what, d.m.View())
		}
	}
}

// waitCommand waits until `mill cmd` started by the TUI exits and returns the screen.
func (d *tuiDriver) waitCommand(cmd string) string {
	d.t.Helper()
	return d.waitFor("mill "+cmd+" to exit", func(s string) bool {
		return strings.Contains(s, "✓ mill "+cmd+":") || strings.Contains(s, "✗ mill "+cmd+":")
	})
}

// waitSuccess waits until `mill cmd` exits and fails the test unless it exited 0.
func (d *tuiDriver) waitSuccess(cmd string) string {
	d.t.Helper()
	s := d.waitCommand(cmd)
	if !strings.Contains(s, "✓ mill "+cmd+": exit code 0") {
		d.t.Fatalf("mill %s did not succeed:\n%s", cmd, s)
	}
	return s
}

// tuiRepo makes an initialized repo on main with a bare origin, the fake runner (planner and
// workers scripted for testdata/tui/plan.json) and host.kind set to hostKind ("" leaves it unset).
func tuiRepo(t *testing.T, hostKind string) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
max_parallel = 2
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if hostKind != "" {
		cfg += "[host]\nkind = \"" + hostKind + "\"\n"
	}
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `{"planner": [{"output": ` + tuiPlan + `}],
"tasks": {
  "g1/lib": ` + taskSteps(`{"lib.txt": "hello\n"}`) + `,
  "g1/app": ` + taskSteps(`{"app.txt": "app\n"}`) + `
}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	addRemote(t, root)
	return root
}

// planAndApproveViaTUI plans g1 with the fake planner (n, typed goal, enter) and approves
// the plan (A), all through key presses.
func planAndApproveViaTUI(t *testing.T, d *tuiDriver) {
	t.Helper()
	d.keys("n")
	d.keys("greet the user")
	d.press(tea.KeyEnter)
	d.waitSuccess("plan greet the user")
	d.waitFor("g1 as a draft in the Goals pane", func(s string) bool { return tuiGoalRow(d.root, "draft").MatchString(s) })
	d.keys("A")
	d.waitSuccess("plan approve g1")
	// The goal row names its repository (the base name of the repository root) and shows the
	// grey pending mark and status, coloured as in the Tasks pane.
	d.waitFor("the approved goal's tasks", func(s string) bool {
		return tuiGoalRow(d.root, "approved").MatchString(s)
	})
}

// runGoalViaTUI runs g1 with R and polls until every task is verified.
func runGoalViaTUI(t *testing.T, d *tuiDriver, root string) {
	t.Helper()
	tuiManualPublish(t, root) // verified tasks stay verified instead of publishing
	d.waitFor("g1 as approved in the Goals pane", func(s string) bool { return tuiGoalRow(root, "approved").MatchString(s) })
	d.keys("R")
	s := openTestStore(t, root)
	// R starts mill run g1 detached; the tasks can only become verified while it runs.
	d.sweWaitForUntil("every task of g1 to be verified", func(string) bool {
		for _, id := range tuiTasks {
			tk, err := s.GetTask(context.Background(), id)
			if err != nil || tk.Status != store.TaskVerified {
				return false
			}
		}
		return true
	}, d.r.sweDetachedEndOf(t, "run", "g1"))
	if code := d.r.waitDetached(t, "run", "g1"); code != 0 {
		b, _ := os.ReadFile(filepath.Join(root, ".mill", "runs", "g1-run.log"))
		t.Fatalf("mill run g1 exited %d; its log:\n%s", code, b)
	}
}

// goalResults describes what the run of g1 produced: each task's status, attempts and the
// diff of its branch against main.
func goalResults(t *testing.T, root string) map[string]string {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	res := map[string]string{}
	for _, id := range tuiTasks {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		atts, err := s.Attempts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		diff, err := gitx.Run(ctx, root, "diff", "main", "mill/"+id)
		if err != nil {
			t.Fatal(err)
		}
		res[id] = fmt.Sprintf("%s, %d attempt(s)\n%s", tk.Status, len(atts), diff)
	}
	return res
}

// tuiTaskRowVerified matches lib's row in the Tasks pane once it is verified; the status may be
// coloured.
var tuiTaskRowVerified = regexp.MustCompile(`lib +(\x1b\[[0-9;]*m)?verified`)

// tuiGoalRow matches the selected Goals row of g1: "> g1", the repository base name of root and
// the status (the status mark and colour codes may sit between). A Needs row ("> g1 — ...") does
// not match.
func tuiGoalRow(root, status string) *regexp.Regexp {
	return regexp.MustCompile(`> g1 +` + regexp.QuoteMeta(filepath.Base(root)) + ` +(\x1b\[[0-9;]*m)?(\S+ )?` + status + `\b`)
}

// tuiReviewRowLibPublished matches the Review row of g1/lib once it is published.
var tuiReviewRowLibPublished = regexp.MustCompile(`g1/lib +(\x1b\[[0-9;]*m)?published`)

// tuiReviewRowAppSelected matches the selected Review row of g1/app.
var tuiReviewRowAppSelected = regexp.MustCompile(`> g1/app `)

func TestTUIPlanRunReviewApproveAndRejectWithExecHost(t *testing.T) {
	t.Parallel()
	root := tuiRepo(t, "exec")
	dashE2EManualPublish(t, root) // the verified tasks wait for an approval in Needs you
	d := newTUIDriver(t, Env{Dir: root, Getenv: fakeGetenv(nil)})
	ctx := context.Background()

	planAndApproveViaTUI(t, d)
	runGoalViaTUI(t, d, root)

	// The dashboard shows the three panes on one screen: the goal's tree in Tasks and the
	// verified tasks to approve (from needs.Compute) in Needs you.
	d.waitFor("the Goals, Tasks and Needs you panes", func(s string) bool {
		return strings.Contains(s, " Goals ") && strings.Contains(s, " Tasks · g1 ") && strings.Contains(s, " Needs you (2)") &&
			tuiTaskRowVerified.MatchString(s)
	})

	// The review queue (v) lists dependencies first: lib before app, though app comes first
	// in the plan.
	d.keys("v")
	screen := d.waitFor("both tasks in Review", func(s string) bool {
		return strings.Contains(s, "> g1/lib") && strings.Contains(s, "g1/app")
	})
	if lib, app := strings.Index(screen, "g1/lib "), strings.Index(screen, "g1/app "); lib < 0 || app < 0 || lib > app {
		t.Fatalf("Review does not list g1/lib before g1/app:\n%s", screen)
	}

	// The detail shows the spec, the gate and the verdict.
	d.press(tea.KeyEnter)
	screen = d.waitFor("the detail of g1/lib", func(s string) bool { return strings.Contains(s, "last gate:") })
	for _, want := range []string{"g1/lib  verified  Lib", "write lib.txt with the greeting", "- lib.txt exists",
		"last verdict: pass: ok", "last gate: passed", "✓ test -f lib.txt (exit 0)"} {
		if !strings.Contains(screen, want) {
			t.Errorf("detail lacks %q:\n%s", want, screen)
		}
	}

	// a approves lib, which publishes it.
	d.keys("a")
	d.waitSuccess("review approve g1/lib")
	s := openTestStore(t, root)
	lib, err := s.GetTask(ctx, "g1/lib")
	if err != nil {
		t.Fatal(err)
	}
	// An approval with nothing to wait for publishes at once: the task is published, its
	// branch row records the pushed commit and the publish event is logged.
	if lib.Status != store.TaskPublished {
		t.Fatalf("g1/lib = %s, want published by the approval", lib.Status)
	}
	if br, err := s.GetBranch(ctx, "g1/lib"); err != nil || br.PublishedSHA == "" || br.PublishedRef == "" {
		t.Fatalf("g1/lib branch = %+v, %v, want the published commit recorded", br, err)
	}
	lastEvent(t, s, "g1/lib", "task-published")

	// x with a reason rejects app.
	d.press(tea.KeyEsc)
	d.waitFor("Review with g1/lib published", func(s string) bool { return tuiReviewRowLibPublished.MatchString(s) })
	d.press(tea.KeyDown)
	d.waitFor("g1/app selected", func(s string) bool { return tuiReviewRowAppSelected.MatchString(s) })
	d.keys("x")
	d.keys("wrong greeting")
	d.press(tea.KeyEnter)
	d.waitSuccess("review reject g1/app -m wrong greeting")
	app, err := s.GetTask(ctx, "g1/app")
	if err != nil {
		t.Fatal(err)
	}
	if app.Status != store.TaskBlocked || app.Reason != "rejected: wrong greeting" || app.Approved {
		t.Fatalf("g1/app = %s (%s) approved=%v, want blocked as rejected", app.Status, app.Reason, app.Approved)
	}
}

func TestTUIRunsGoalInHerdrTabsLikeExecHost(t *testing.T) {
	t.Parallel()
	execRoot := tuiRepo(t, "exec")
	d := newTUIDriver(t, Env{Dir: execRoot, Getenv: fakeGetenv(nil)})
	planAndApproveViaTUI(t, d)
	runGoalViaTUI(t, d, execRoot)
	want := goalResults(t, execRoot)

	lookPath, log := fakeHerdr(t)
	root := tuiRepo(t, "auto")
	d = newTUIDriver(t, Env{Dir: root, Getenv: fakeGetenv(map[string]string{"HERDR_ENV": "1"}), LookPath: lookPath})
	planAndApproveViaTUI(t, d)
	runGoalViaTUI(t, d, root)

	got := goalResults(t, root)
	for _, id := range tuiTasks {
		if got[id] != want[id] {
			t.Errorf("%s under herdr:\n%s\nunder exec:\n%s", id, got[id], want[id])
		}
	}

	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the fake herdr was never called: %v", err)
	}
	counts := map[string]int{}
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || (f[0] != "tab" && f[0] != "pane") {
			t.Fatalf("unexpected herdr call %q in:\n%s", l, b)
		}
		if f[0] == "tab" && f[1] == "create" && (!strings.Contains(l, " --label mill ") || strings.Contains(l, "--focus")) {
			t.Fatalf("tab create %q lacks the mill label or asks for focus", l)
		}
		counts[f[0]+" "+f[1]]++
	}
	// Each task's gate runs check_cmd and the task's check, each in its own tab.
	created := counts["tab create"]
	if created < 2*len(tuiTasks) || counts["pane run"] != created || counts["tab close"] != created || len(counts) != 3 {
		t.Fatalf("herdr calls = %v, want a tab create, pane run and tab close per worker process:\n%s", counts, b)
	}
}

func TestTUIRunWithHerdrHostOutsideHerdrShowsError(t *testing.T) {
	t.Parallel()
	root := tuiRepo(t, "")
	d := newTUIDriver(t, Env{Dir: root, Getenv: fakeGetenv(nil)})
	planAndApproveViaTUI(t, d)
	// Planning needs a host too, so host.kind = herdr is set only before the run.
	useHostKind(t, root, "herdr")

	d.waitFor("g1 as approved in the Goals pane", func(s string) bool { return tuiGoalRow(root, "approved").MatchString(s) })
	d.keys("R")
	d.waitFor("the background start of mill run g1", func(s string) bool {
		return strings.Contains(s, "started mill run g1 in the background; log .mill/runs/g1-run.log")
	})
	if code := d.r.waitDetached(t, "run", "g1"); code != 1 {
		t.Errorf("mill run g1 exited %d, want 1", code)
	}
	b, err := os.ReadFile(filepath.Join(root, ".mill", "runs", "g1-run.log"))
	if err != nil {
		t.Fatal(err)
	}
	if want := "mill run: host.kind = herdr needs mill to run inside a herdr pane (HERDR_ENV=1) with herdr on PATH"; !strings.Contains(string(b), want) {
		t.Errorf("the run log lacks %q:\n%s", want, b)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/lib")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending {
		t.Errorf("g1/lib = %s after the refused run, want pending", tk.Status)
	}
}
