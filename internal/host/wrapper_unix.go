//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The worker wrapper protocol shared by the terminal hosts (herdr, tmux): the worker runs in a
// window of a terminal multiplexer, but its stdout, stderr, pid and exit code all go through
// files written by a wrapper script, so results never depend on the window.

// Defaults of the terminal hosts' polling settings.
const (
	defaultPoll         = 50 * time.Millisecond
	defaultStartTimeout = 30 * time.Second
	defaultGrace        = 2 * time.Second
)

// orDefault returns d, or def when d is unset.
func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// pgrunPrefix returns the argv prefix that starts the worker in a new process group: pgrun,
// or the running mill binary with `__pgrun --` when pgrun is empty. kind names the host in
// errors.
func pgrunPrefix(kind string, pgrun []string) ([]string, error) {
	if len(pgrun) > 0 {
		return pgrun, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("%s host: find the mill binary to start the worker's process group with `mill __pgrun`: %w; set host.kind = \"exec\" to run workers without %s", kind, err, kind)
	}
	return []string{exe, "__pgrun", "--"}, nil
}

// terminal is a terminal multiplexer a host runs each worker in.
type terminal interface {
	// kind names the terminal in errors, e.g. "herdr".
	kind() string
	// open opens a new window labelled label in dir and runs argv in it. ctx is the context
	// Start was given. record is a file next to the wrapper's files where the terminal may
	// record the window for crash recovery. On failure open leaves no window open.
	open(ctx context.Context, label, dir string, argv []string, record string) (window, error)
}

// window is a terminal window running one worker.
type window interface {
	// close closes the window; the handle calls it once.
	close() error
	// exists reports whether the window is still open. A terminal that cannot ask reports
	// true: a closed window is then detected through its wrapper dying.
	exists() (bool, error)
	// String describes the window for error messages, e.g. "herdr tab t1".
	String() string
}

// wrapperConfig holds a terminal host's settings, defaults applied.
type wrapperConfig struct {
	poll         time.Duration // how often pid and exit files are polled
	startTimeout time.Duration // how long Start waits for the pid file
	grace        time.Duration // how long Wait waits for the exit file once the wrapper is gone
	stopGrace    time.Duration // how long a stopped worker's tree has to exit after SIGTERM; 0 = StopGrace
	pgrun        []string      // argv prefix that starts the worker in a new process group; empty = pgrunPrefix's default

	keepFailed time.Duration               // how long a failed worker's window stays open; 0 = close at once
	afterFunc  func(time.Duration, func()) // schedules the delayed close; nil = time.AfterFunc
	errors     io.Writer                   // receives errors of delayed closes; nil = os.Stderr

	now   func() time.Time    // the clock of every deadline and grace period; nil = time.Now
	sleep func(time.Duration) // waits between polls; nil = time.Sleep
}

// startWrapped writes the wrapper for spec, runs it in a new window of term and waits for
// the worker's pid.
func startWrapped(ctx context.Context, term terminal, cfg wrapperConfig, spec ProcSpec) (*wrapperHandle, error) {
	kind := term.kind()
	if len(spec.Argv) == 0 {
		return nil, fmt.Errorf("%s host: empty argv", kind)
	}
	if spec.StdinPath != "" {
		if _, err := os.Stat(spec.StdinPath); err != nil {
			return nil, fmt.Errorf("%s host: stdin: %w", kind, err)
		}
	}
	for _, p := range []string{spec.StdoutPath, spec.StderrPath} {
		if p == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, fmt.Errorf("%s host: %w", kind, err)
		}
	}
	pgrun, err := pgrunPrefix(kind, cfg.pgrun)
	if err != nil {
		return nil, err
	}
	files, err := writeKindWrapper(kind, spec, pgrun)
	if err != nil {
		return nil, fmt.Errorf("%s host: %w", kind, err)
	}

	dir := spec.Dir
	if dir == "" {
		if dir, err = os.Getwd(); err != nil {
			return nil, fmt.Errorf("%s host: working directory: %w", kind, err)
		}
	}
	win, err := term.open(ctx, "mill "+workerName(spec), dir, []string{"sh", files.wrapper}, files.tab)
	if err != nil {
		return nil, err
	}
	hd := &wrapperHandle{kind: kind, cfg: cfg, ctx: ctx, win: win, files: files, done: make(chan struct{}), watched: make(chan struct{})}
	pid, wrapperPID, err := hd.waitPID()
	if errors.Is(err, errStartCancelled) || (err == nil && ctx.Err() != nil) {
		return nil, hd.abandonStart()
	}
	if err != nil {
		return nil, errors.Join(err, hd.closeWindow())
	}
	hd.pid, hd.wrapperPID = pid, wrapperPID

	go func() {
		defer close(hd.watched)
		select {
		case <-ctx.Done():
			// Wait returns this error alongside the exit.
			err := hd.Kill()
			hd.mu.Lock()
			hd.killErr = err
			hd.mu.Unlock()
		case <-hd.done:
		}
	}()
	return hd, nil
}

// workerName is the name shown in the window label and the notice line.
func workerName(spec ProcSpec) string {
	name := strings.TrimSpace(strings.Join(strings.Fields(spec.Name), " "))
	if name == "" {
		return "worker"
	}
	return name
}

// reapNudger is a window whose terminal server may miss the exit of its pane process and
// leave it a zombie; nudgeReap makes the server reap its exited children.
type reapNudger interface {
	nudgeReap() error
}

// wrapperFiles are the files one run uses to talk to mill.
type wrapperFiles struct {
	wrapper, pid, rc, exit, tab string
	cpu                         string // the `times` output of the shell that ran the command
}

// writeWrapper writes the herdr host's wrapper.
func writeWrapper(spec ProcSpec, pgrun []string) (wrapperFiles, error) {
	return writeKindWrapper("herdr", spec, pgrun)
}

// writeKindWrapper writes the wrapper script into the log directory, naming its files and
// comment after the host kind. Run as `sh wrapper`, it
// prints a notice naming the worker, then starts itself again as `sh wrapper run <pid>`
// through the pgrun prefix, which makes the inner copy the leader of a new process group
// without job control, so its pid is the group id. That inner copy writes its own pid and
// the outer one, runs the command and records its exit code; the outer copy survives a kill
// of the group and writes the final exit code atomically. Before the exit code, the shell
// that ran the command records the CPU time of its children with `times` in the cpu file.
func writeKindWrapper(kind string, spec ProcSpec, pgrun []string) (wrapperFiles, error) {
	dir := spec.LogDir
	if dir == "" && spec.StdoutPath != "" {
		dir = filepath.Dir(spec.StdoutPath)
	}
	if dir == "" {
		d, err := os.MkdirTemp("", "mill-"+kind+"-")
		if err != nil {
			return wrapperFiles{}, fmt.Errorf("log dir: %w", err)
		}
		dir = d
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return wrapperFiles{}, fmt.Errorf("log dir: %w", err)
	}
	f, err := os.CreateTemp(dir, kind+"-*.sh")
	if err != nil {
		return wrapperFiles{}, fmt.Errorf("wrapper: %w", err)
	}
	base := strings.TrimSuffix(f.Name(), ".sh")
	files := wrapperFiles{wrapper: f.Name(), pid: base + ".pid", rc: base + ".rc", exit: base + ".exit", tab: base + ".tab", cpu: base + ".cpu"}

	orNull := func(p string) string {
		if p == "" {
			return "/dev/null"
		}
		return p
	}
	cmd := []string{"env", "-i"}
	for _, kv := range spec.Env {
		cmd = append(cmd, shQuote(kv))
	}
	for _, a := range spec.Argv {
		cmd = append(cmd, shQuote(a))
	}
	cd := ""
	if spec.Dir != "" {
		cd = "cd " + shQuote(spec.Dir) + " && "
	}
	prefix := make([]string, len(pgrun))
	for i, a := range pgrun {
		prefix[i] = shQuote(a)
	}
	w, pid, rc, exit, cpu := shQuote(files.wrapper), shQuote(files.pid), shQuote(files.rc), shQuote(files.exit), shQuote(files.cpu)
	script := "#!/bin/sh\n" +
		"# mill " + kind + " wrapper" + strings.ReplaceAll(" "+spec.Name, "\n", " ") + "\n" +
		"if [ \"$1\" = run ]; then\n" +
		"  printf '%s %s\\n' \"$$\" \"$2\" > " + pid + ".tmp && mv " + pid + ".tmp " + pid + " || exit 1\n" +
		"  { " + cd + strings.Join(cmd, " ") + " < " + shQuote(orNull(spec.StdinPath)) + " 2>> " + shQuote(orNull(spec.StderrPath)) +
		"; code=$?; times > " + cpu + ".tmp && mv " + cpu + ".tmp " + cpu +
		"; printf '%s\\n' \"$code\" > " + rc + ".tmp && mv " + rc + ".tmp " + rc + "; } | tee -a " + shQuote(orNull(spec.StdoutPath)) + "\n" +
		"  exit 0\n" +
		"fi\n" +
		"printf '%s\\n' " + shQuote("mill worker: "+workerName(spec)+". Closing this tab stops the task.") + "\n" +
		strings.Join(prefix, " ") + " sh " + w + " run \"$$\" &\n" +
		"wait \"$!\"\n" +
		"code=$?\n" +
		"if [ -f " + rc + " ]; then code=$(cat " + rc + "); fi\n" +
		"printf '%s\\n' \"$code\" > " + exit + ".tmp && mv " + exit + ".tmp " + exit + "\n"
	if _, err := f.WriteString(script); err != nil {
		f.Close()
		return wrapperFiles{}, fmt.Errorf("wrapper: %w", err)
	}
	if err := f.Close(); err != nil {
		return wrapperFiles{}, fmt.Errorf("wrapper: %w", err)
	}
	return files, nil
}

// shQuote quotes s as a single POSIX sh word.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// wrapperHandle is a worker started through the wrapper in a terminal window.
type wrapperHandle struct {
	kind       string // names the host in errors, e.g. "herdr"
	cfg        wrapperConfig
	ctx        context.Context
	win        window
	files      wrapperFiles
	pid        int           // the worker's process group leader
	wrapperPID int           // the outer wrapper, which writes the exit file
	done       chan struct{} // closed when Wait has seen the exit
	// closed when the context watcher has returned
	watched chan struct{}

	mu      sync.Mutex
	killed  bool
	killErr error

	closeOnce sync.Once
	closeErr  error
}

func (h *wrapperHandle) PID() int { return h.pid }

// now reads the handle's clock.
func (h *wrapperHandle) now() time.Time {
	if h.cfg.now == nil {
		return time.Now()
	}
	return h.cfg.now()
}

// pause waits one poll interval on the handle's clock.
func (h *wrapperHandle) pause() {
	if h.cfg.sleep == nil {
		time.Sleep(h.cfg.poll)
		return
	}
	h.cfg.sleep(h.cfg.poll)
}

// stopTree stops the process tree of pid with StopTree, waiting out the stop grace on the
// handle's clock.
func (h *wrapperHandle) stopTree(pid int) error {
	clk := rclkClock{now: h.now, sleep: h.cfg.sleep}
	if clk.sleep == nil {
		clk.sleep = time.Sleep
	}
	table := func() (map[int]ProcInfo, error) { return ProcessTable("") }
	return stopTree(pid, orDefault(h.cfg.stopGrace, StopGrace), orDefault(h.cfg.poll, defaultPoll), clk, table)
}

// closeWindow closes the worker's window once; later calls return the first result.
func (h *wrapperHandle) closeWindow() error {
	h.closeOnce.Do(func() { h.closeErr = h.win.close() })
	return h.closeErr
}

// releaseWindow closes the window of a worker that has ended. With keepFailed set, the
// window of a failed worker that nobody stopped through Kill is closed later by a timer
// instead; an error of that close has no caller left, so it goes to the error sink.
func (h *wrapperHandle) releaseWindow(failed bool) error {
	h.mu.Lock()
	killed := h.killed
	h.mu.Unlock()
	if !failed || killed || h.cfg.keepFailed <= 0 {
		return h.closeWindow()
	}
	after := h.cfg.afterFunc
	if after == nil {
		after = func(d time.Duration, f func()) { time.AfterFunc(d, f) }
	}
	after(h.cfg.keepFailed, func() {
		err := h.closeWindow()
		if err == nil {
			return
		}
		sink := h.cfg.errors
		if sink == nil {
			sink = os.Stderr
		}
		fmt.Fprintf(sink, "%s host: close %s, kept open after its worker failed: %v; close %s by hand if it is still open\n", h.kind, h.win, err, h.win)
	})
	return nil
}

// errStartCancelled is returned by waitPID when Start's context is done before the pid file
// appears.
var errStartCancelled = errors.New("start cancelled")

// readPID returns the pids in the pid file, or ok=false while it is missing or incomplete.
func (h *wrapperHandle) readPID() (pid, wrapperPID int, ok bool) {
	b, err := os.ReadFile(h.files.pid)
	if err != nil {
		return 0, 0, false
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, 0, false
	}
	pid, err1 := strconv.Atoi(f[0])
	wpid, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil || pid <= 0 || wpid <= 0 {
		return 0, 0, false
	}
	return pid, wpid, true
}

// abandonStart ends a start whose context was done after the window opened: it stops the
// worker's process tree once the wrapper has named it, closes the window, which ends the
// wrapper, and stops the tree again in case the wrapper named it meanwhile. The error, a
// host failure, names the cancellation.
func (h *wrapperHandle) abandonStart() error {
	var errs []error
	killed := 0
	kill := func() {
		pid, _, ok := h.readPID()
		if !ok || pid == killed {
			return
		}
		killed = pid
		if err := h.stopTree(pid); err != nil {
			errs = append(errs, fmt.Errorf("%s host: stop the process tree of the cancelled worker %d: %w; stop it by hand", h.kind, pid, err))
		}
	}
	kill()
	if err := h.closeWindow(); err != nil {
		errs = append(errs, fmt.Errorf("%s host: close %s of the cancelled worker: %w; close it by hand", h.kind, h.win, err))
	}
	kill()
	cause := fmt.Errorf("%s host: start cancelled after %s opened (%w): closed it without running the worker", h.kind, h.win, context.Cause(h.ctx))
	return hostFailure(errors.Join(append([]error{cause}, errs...)...))
}

// waitPID waits for the pid file, which holds the pid of the worker's process group leader
// and the pid of the outer wrapper that writes the exit file. It returns errStartCancelled
// once Start's context is done.
func (h *wrapperHandle) waitPID() (pid, wrapperPID int, err error) {
	deadline := h.now().Add(h.cfg.startTimeout)
	for {
		if pid, wpid, ok := h.readPID(); ok {
			return pid, wpid, nil
		}
		if h.ctx.Err() != nil {
			return 0, 0, errStartCancelled
		}
		if h.now().After(deadline) {
			return 0, 0, fmt.Errorf("%s host: the wrapper never wrote its pid to %s within %s: check %s for errors", h.kind, h.files.pid, h.cfg.startTimeout, h.win)
		}
		h.pause()
	}
}

// readExit returns the code from the exit file, or ok=false while it does not exist yet.
func (h *wrapperHandle) readExit() (code int, ok bool, err error) {
	b, err := os.ReadFile(h.files.exit)
	if errors.Is(err, os.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("%s host: exit file: %w", h.kind, err)
	}
	code, err = strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		return 0, false, fmt.Errorf("%s host: exit file %s holds %q, not an exit code", h.kind, h.files.exit, strings.TrimSpace(string(b)))
	}
	return code, true, nil
}

// wrapperRunning reports whether the outer wrapper still runs: its pid is alive (a zombie
// is not) and still runs the wrapper script.
func (h *wrapperHandle) wrapperRunning() (bool, error) {
	_, command, alive, err := ProcessInfo(h.wrapperPID)
	if err != nil {
		return false, err
	}
	return alive && strings.Contains(command, h.files.wrapper), nil
}

// wrapperReaped reports whether the outer wrapper has exited and its parent has reaped it:
// its pid is gone, or runs another command (it was reused). A zombie wrapper, exited but not
// reaped yet, is not reaped.
func (h *wrapperHandle) wrapperReaped() (bool, error) {
	_, command, alive, err := ProcessInfo(h.wrapperPID)
	if err != nil {
		return false, err
	}
	if alive {
		// A process that is exiting has released its memory, and with it its command line,
		// before it becomes a zombie: ps then shows its name in brackets. It is not reaped yet.
		if strings.HasPrefix(command, "[") && strings.HasSuffix(command, "]") {
			return false, nil
		}
		return !strings.Contains(command, h.files.wrapper), nil
	}
	// Not alive: gone, or a zombie. Only a pid that is gone is reaped; EPERM is a process of
	// another user, which the reaped pid now names.
	switch err := syscall.Kill(h.wrapperPID, 0); {
	case err == nil:
		return false, nil
	case errors.Is(err, syscall.ESRCH), errors.Is(err, syscall.EPERM):
		return true, nil
	default:
		return false, fmt.Errorf("signal 0 to pid %d: %w", h.wrapperPID, err)
	}
}

// waitWrapperExited waits, until deadline, for the outer wrapper, which has written the exit
// file, to exit and be reaped by its parent. The window is closed only after that. The
// wrapper is the pane process of a tmux window (its shell execs the window command), so the
// tmux server reaps it, and only when SIGCHLD reaches its handler. kill-window runs the
// libutempter helper to remove the pane's utmp record (window_pane_destroy calls
// utempter_remove_record), and libutempter sets SIGCHLD to SIG_DFL while it forks and waits
// for that helper. A pane process that exits in that window raises a SIGCHLD the kernel
// discards, so it stays a zombie until another child of the server exits, which can be never.
// A wrapper that is reaped before its window is closed cannot be lost that way.
func (h *wrapperHandle) waitWrapperExited(deadline time.Time) error {
	reaped, err := h.pollWrapperReaped(deadline)
	if err != nil {
		return err
	}
	if !reaped {
		return fmt.Errorf("%s host: wrapper %d wrote %s but after %s it still runs or its terminal has not reaped it: stop it and close %s by hand", h.kind, h.wrapperPID, h.files.exit, h.cfg.startTimeout, h.win)
	}
	return nil
}

// pollWrapperReaped polls until the outer wrapper is reaped, and returns false when deadline
// passes first.
//
// A terminal whose server can lose the SIGCHLD of a pane process (reapNudger) is told to
// reap on every few polls, so a wrapper it has not reaped is never stuck as a zombie.
func (h *wrapperHandle) pollWrapperReaped(deadline time.Time) (bool, error) {
	nudger, _ := h.win.(reapNudger)
	for polls := 0; ; polls++ {
		reaped, err := h.wrapperReaped()
		if err != nil {
			return false, fmt.Errorf("%s host: check wrapper %d after it wrote %s: %w; close %s by hand", h.kind, h.wrapperPID, h.files.exit, err, h.win)
		}
		if reaped {
			return true, nil
		}
		if h.now().After(deadline) {
			return false, nil
		}
		if nudger != nil && polls%5 == 0 {
			if err := nudger.nudgeReap(); err != nil {
				return false, fmt.Errorf("%s host: make the terminal reap wrapper %d: %w; close %s by hand", h.kind, h.wrapperPID, err, h.win)
			}
		}
		h.pause()
	}
}

// wrapperGone reports whether the outer wrapper has died: it is gone, or its pid now runs
// another command, or its window was closed. A wrapper that died never writes the exit file.
func (h *wrapperHandle) wrapperGone() (bool, error) {
	up, err := h.wrapperRunning()
	if err != nil {
		return false, fmt.Errorf("%s host: check wrapper %d in %s: %w", h.kind, h.wrapperPID, h.win, err)
	}
	if !up {
		return true, nil
	}
	open, err := h.win.exists()
	if err != nil {
		return false, fmt.Errorf("%s host: check %s: %w", h.kind, h.win, err)
	}
	return !open, nil
}

// waitExit polls for the exit file. It gives up, with lost=true, when the wrapper has died
// and the file has not appeared within the grace period (the window was closed or the
// wrapper killed), or when the context was cancelled and the file has not appeared within
// StartTimeout plus the grace period.
func (h *wrapperHandle) waitExit() (code int, lost bool, err error) {
	grace := h.cfg.grace
	checkEvery := grace / 4
	var lastCheck, goneAt, cancelDeadline time.Time
	for {
		code, ok, err := h.readExit()
		if err != nil || ok {
			return code, false, err
		}
		now := h.now()
		if cancelDeadline.IsZero() && h.ctx.Err() != nil {
			cancelDeadline = now.Add(h.cfg.startTimeout + grace)
		}
		if !cancelDeadline.IsZero() && now.After(cancelDeadline) {
			return -1, true, fmt.Errorf("%s host: cancelled, but the wrapper in %s never wrote %s: the attempt is lost; close %s by hand if it is still open", h.kind, h.win, h.files.exit, h.win)
		}
		if goneAt.IsZero() && now.Sub(lastCheck) >= checkEvery {
			lastCheck = now
			gone, err := h.wrapperGone()
			if err != nil {
				return -1, true, err
			}
			if gone {
				goneAt = now
			}
		}
		if !goneAt.IsZero() && now.Sub(goneAt) >= grace {
			return -1, true, fmt.Errorf("%s host: the %s pane running the worker (%s) was closed or killed before %s was written: the attempt is lost", h.kind, h.kind, h.win, h.files.exit)
		}
		h.pause()
	}
}

func (h *wrapperHandle) Wait() (Exit, error) {
	code, lost, err := h.waitExit()
	close(h.done)
	<-h.watched
	if err != nil {
		ex := Exit{Code: -1}
		if lost {
			// Whatever the worker left running goes with it, and nothing writes to the
			// run's files once Wait has returned.
			ex.Signaled = true
			err = errors.Join(err, h.stopLost())
		}
		return ex, errors.Join(err, h.releaseWindow(lost))
	}
	// The exit code is read, so a wrapper that is never reaped does not fail the attempt:
	// another window's kill-window on the same tmux server can drop the SIGCHLD of a wrapper
	// that exits normally, and that zombie must not fail an attempt that succeeded.
	// Kill anything the process left running in its group (e.g. backgrounded children).
	killErr := KillGroup(h.pid)
	// A terminal that can be nudged to reap (tmux) gets its wrapper reaped before the window
	// closes: a kill-window that runs while the wrapper exits can swallow the SIGCHLD the
	// server reaps it with (see waitWrapperExited), and a nudge after the close may find the
	// server already tidied up. A wrapper still not reaped after StartTimeout is not an error
	// here, the attempt's result is known; the window is closed regardless.
	if _, ok := h.win.(reapNudger); ok {
		if _, err := h.pollWrapperReaped(h.now().Add(h.cfg.startTimeout)); err != nil {
			killErr = errors.Join(killErr, err)
		}
	}
	h.mu.Lock()
	killed := h.killed
	killErr = errors.Join(killErr, h.killErr)
	h.mu.Unlock()
	ex := Exit{Code: code, Signaled: code > 128 || killed}
	ex.CPU, ex.CPUKnown = readCPUFile(h.files.cpu)
	return ex, errors.Join(killErr, h.releaseWindow(code != 0))
}

// stopLost ends a lost attempt: it stops the worker's process tree and waits, up to
// StartTimeout, until the outer wrapper has exited and no process is left in the group.
// The wrapper outlives a closed window when the terminal does not kill it (it then writes
// the exit file once the worker dies), so without the wait it could write after Wait.
func (h *wrapperHandle) stopLost() error {
	if err := h.stopTree(h.pid); err != nil {
		return fmt.Errorf("%s host: stop the process tree of the lost worker %d: %w", h.kind, h.pid, err)
	}
	deadline := h.now().Add(h.cfg.startTimeout)
	for {
		wrapperUp, err := h.wrapperRunning()
		if err != nil {
			return fmt.Errorf("%s host: check wrapper %d after killing the lost worker's process group %d: %w; stop the wrapper by hand if it still runs", h.kind, h.wrapperPID, h.pid, err)
		}
		members, err := GroupMembers(h.pid)
		if err != nil {
			return fmt.Errorf("%s host: check the lost worker's process group %d after killing it: %w; look for its processes with ps and stop them by hand", h.kind, h.pid, err)
		}
		if !wrapperUp && len(members) == 0 {
			return nil
		}
		if h.now().After(deadline) {
			var left []string
			if wrapperUp {
				left = append(left, fmt.Sprintf("wrapper %d is still running", h.wrapperPID))
			}
			if len(members) > 0 {
				left = append(left, fmt.Sprintf("process group %d still holds pids %v", h.pid, members))
			}
			return fmt.Errorf("%s host: killed the lost worker's process group %d, but after %s %s: stop them by hand", h.kind, h.pid, h.cfg.startTimeout, strings.Join(left, " and "))
		}
		h.pause()
	}
}

// Kill stops the worker's process tree (SIGTERM, then SIGKILL after the stop grace), waits for the wrapper to record the exit and to be reaped,
// and closes the window.
func (h *wrapperHandle) Kill() error {
	h.mu.Lock()
	h.killed = true
	h.mu.Unlock()
	if err := h.stopTree(h.pid); err != nil {
		return fmt.Errorf("%s host: stop the process tree of worker %d: %w", h.kind, h.pid, err)
	}
	deadline := h.now().Add(h.cfg.startTimeout)
	for {
		_, ok, err := h.readExit()
		if err != nil {
			return err
		}
		if ok {
			if err := h.waitWrapperExited(deadline); err != nil {
				return err
			}
			return h.closeWindow()
		}
		if h.now().After(deadline) {
			return fmt.Errorf("%s host: process group %d killed but %s never appeared: close %s by hand", h.kind, h.pid, h.files.exit, h.win)
		}
		h.pause()
	}
}

// readCPUFile reads the cpu file the wrapper writes with `times`: a line with the shell's own
// user and system time, then a line with those of its children, such as "0m1.250s 0m0.031s".
// It returns the children's user plus system time, or ok=false when the file is missing or
// does not hold that output.
func readCPUFile(path string) (time.Duration, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, false
	}
	return parseTimes(string(b))
}

// parseTimes parses the output of the shell's `times`; see readCPUFile.
func parseTimes(s string) (time.Duration, bool) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) != 2 || len(strings.Fields(lines[0])) != 2 {
		return 0, false
	}
	f := strings.Fields(lines[1])
	if len(f) != 2 {
		return 0, false
	}
	var total time.Duration
	for _, field := range f {
		d, ok := parseTimesField(field)
		if !ok {
			return 0, false
		}
		total += d
	}
	return total, true
}

// parseTimesField parses one `times` value, minutes and seconds such as "1m2.500s".
func parseTimesField(s string) (time.Duration, bool) {
	rest, ok := strings.CutSuffix(s, "s")
	if !ok {
		return 0, false
	}
	mins, sec, ok := strings.Cut(rest, "m")
	if !ok || mins == "" || sec == "" || strings.Trim(mins, "0123456789") != "" || strings.Trim(sec, "0123456789.") != "" {
		return 0, false
	}
	m, err := strconv.Atoi(mins)
	if err != nil {
		return 0, false
	}
	secs, err := strconv.ParseFloat(sec, 64)
	if err != nil {
		return 0, false
	}
	return time.Duration(m)*time.Minute + time.Duration(secs*float64(time.Second)), true
}
