// Package hook runs the operator's on_publish, on_update, on_event and status shell commands.
package hook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
)

// RunEvent is the event kind recorded for every hook run.
const RunEvent = "hook-run"

const (
	tailLines = 20
	tailBytes = 4 << 10
	// keepBytes bounds how much output is buffered before the tail is cut.
	keepBytes = 64 << 10
	// waitDelay bounds how long Wait waits for output pipes after the process is gone.
	waitDelay = 2 * time.Second
)

// Result describes one hook run. Skipped is set when no command is configured.
type Result struct {
	Skipped  bool
	ExitCode int
	TimedOut bool
	Tail     string // the tail of stdout and stderr combined
	Duration time.Duration
	// Stdout is what a status hook printed on stdout (up to the last 64 KiB); empty for
	// other events.
	Stdout string
	// Status is the document a status hook printed, set when the run succeeded.
	Status *Status
	// statusErr is why a status hook that exited 0 has no Status.
	statusErr error
}

// Failed reports whether the hook failed: it exited non-zero, timed out, or (for a status
// hook) printed no valid mill/status@1 document.
func (r Result) Failed() bool {
	return r.TimedOut || r.ExitCode != 0 || r.statusErr != nil
}

// Runner runs hooks from the repository root and records each run as a RunEvent.
type Runner struct {
	Store  *store.Store
	Cfg    config.Config
	Root   string
	Stderr io.Writer
	Now    func() time.Time
	// After starts the hook's timeout; the returned channel fires when it expires. Nil means
	// time.After. Tests inject it to time a hook out at a moment they choose.
	After func(time.Duration) <-chan time.Time
}

// Run runs the hook configured for event ("publish", "update", "status", "ready", "stale",
// "rerun", "pr-state", "pr-list", "pr-comments", or one of the on_event events: "blocked",
// "failed", "verified", "landed", "needs_you" and "run_died") with doc as JSON on stdin. A status hook's stdout is parsed as a mill/status@1
// document into Result.Status. The hook's own failure is reported on Stderr and in the
// Result; the returned error only covers failing to prepare the run or to record the event.
// Forge queries (pr-state and pr-list) belong to no task: they are neither recorded nor
// reported on Stderr, and their stdout is kept in Result.Stdout for the caller to parse.
func (r Runner) Run(ctx context.Context, event, goalID, taskID string, doc any) (Result, error) {
	var command string
	switch event {
	case "publish":
		command = r.Cfg.OnPublish
	case "update":
		command = r.Cfg.OnUpdate
	case EventStatus, EventReady, EventStale, EventRerun, EventPRState, EventPRList, EventPRComments:
		command = r.Cfg.Status
	case EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou, EventRunDied:
		command = r.Cfg.OnEvent
	default:
		return Result{}, fmt.Errorf("unknown hook event %q: use publish, update, status, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s, %s or %s",
			event, EventReady, EventStale, EventRerun, EventPRState, EventPRList, EventPRComments, EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou, EventRunDied)
	}
	if command == "" {
		return Result{Skipped: true}, nil
	}
	query := event == EventPRState || event == EventPRList || event == EventPRComments
	name := "hook on_" + event
	switch {
	case event == EventStatus:
		name = "status hook"
	case event == EventReady || event == EventStale || event == EventRerun:
		name = "status hook (" + event + ")"
	case query:
		name = "status hook (" + event + ")"
	case IsOnEvent(event):
		name = "hook on_event (" + event + ")"
	}
	stdin, err := json.Marshal(doc)
	if err != nil {
		if query {
			return Result{}, fmt.Errorf("%s: encode stdin document: %w", name, err)
		}
		return Result{}, fmt.Errorf("%s for %s: encode stdin document: %w", name, cmp.Or(taskID, "goal "+goalID), err)
	}
	now := r.Now
	if now == nil {
		now = time.Now
	}

	env := append(host.WorkerEnv(r.Cfg.HookEnv...), "MILL_HOOK_EVENT="+event)
	start := now()
	out := run(ctx, r.Root, command, env, stdin, r.Cfg.HookTimeout.Duration, r.After, event == EventStatus || query)
	res := Result{
		ExitCode: out.exitCode,
		TimedOut: out.timedOut,
		Tail:     out.tail,
		Duration: now().Sub(start),
		Stdout:   out.stdout,
	}
	if event == EventStatus && !res.TimedOut && res.ExitCode == 0 {
		st, err := ParseStatus([]byte(res.Stdout))
		if err != nil {
			res.statusErr = err
		} else {
			res.Status = &st
		}
	}

	if query {
		return res, nil
	}

	data := store.HookRunData{
		Event:      event,
		Command:    command,
		ExitCode:   res.ExitCode,
		DurationMS: res.Duration.Milliseconds(),
		OutputTail: res.Tail,
		TimedOut:   res.TimedOut,
	}
	if res.statusErr != nil {
		data.Error = res.statusErr.Error()
	}
	recordCtx := ctx
	if res.TimedOut {
		// The deadline that timed the hook out may be ctx's own; the run is still recorded.
		recordCtx = context.WithoutCancel(ctx)
	}
	// A successful publish or update run that printed a URL records it as the task's PR URL
	// in the same transaction.
	if err := r.Store.RecordHookRun(recordCtx, goalID, taskID, data); err != nil {
		return res, fmt.Errorf("record %s event for %s of %s: %w", RunEvent, name, cmp.Or(taskID, "goal "+goalID), err)
	}

	if r.Stderr == nil {
		return res, nil
	}
	rerun := fmt.Sprintf("re-run it with `mill hook run %s`", taskID)
	subject := taskID
	switch {
	case event == EventStatus:
		rerun = "it runs again after status_interval"
	case event == EventReady || event == EventStale || event == EventRerun:
		rerun = "the keeper sends it again in its next pass"
	case IsOnEvent(event) && taskID != "":
		rerun = fmt.Sprintf("re-run it with `mill hook run %s --event %s`", taskID, event)
	case IsOnEvent(event):
		// A goal-level needs_you item: there is no task to re-run the hook for.
		subject = "goal " + goalID
		rerun = "the item is reported again when it reappears"
	}
	switch {
	case res.TimedOut || res.ExitCode != 0:
		status := fmt.Sprintf("exit %d", res.ExitCode)
		if res.TimedOut {
			status = fmt.Sprintf("timed out after %s", r.Cfg.HookTimeout.Duration)
		}
		fmt.Fprintf(r.Stderr, "%s for %s failed (%s): %s; %s\n", name, subject, status, res.Tail, rerun)
	case res.statusErr != nil:
		fmt.Fprintf(r.Stderr, "status hook printed no mill/status@1 JSON: %s\n(%s for %s: %v; fix the hook to print a mill/status@1 object on stdout; %s)\n",
			res.Tail, name, taskID, res.statusErr, rerun)
	}
	return res, nil
}

// Check runs cmd the way Run would, with MILL_HOOK_CHECK=1 set and no stdin, for doctor.
// It returns the output tail and an error when the command fails or times out.
func Check(ctx context.Context, cfg config.Config, root, cmd string) (string, error) {
	return check(ctx, cfg, root, cmd, host.WorkerEnv(cfg.HookEnv...))
}

// CheckEvent is Check with MILL_HOOK_EVENT=event also set, for checking a hook that tells
// events apart.
func CheckEvent(ctx context.Context, cfg config.Config, root, cmd, event string) (string, error) {
	return check(ctx, cfg, root, cmd, append(host.WorkerEnv(cfg.HookEnv...), "MILL_HOOK_EVENT="+event))
}

func check(ctx context.Context, cfg config.Config, root, cmd string, env []string) (string, error) {
	env = append(env, "MILL_HOOK_CHECK=1")
	out := run(ctx, root, cmd, env, nil, cfg.HookTimeout.Duration, nil, false)
	switch {
	case out.timedOut:
		return out.tail, fmt.Errorf("hook check %q timed out after %s", cmd, cfg.HookTimeout.Duration)
	case out.exitCode != 0:
		return out.tail, fmt.Errorf("hook check %q failed (exit %d)", cmd, out.exitCode)
	}
	return out.tail, nil
}

type outcome struct {
	exitCode int
	timedOut bool
	tail     string // of stdout and stderr combined
	stdout   string // set only when stdout was captured separately
}

// run executes `sh -c command` in its own process group, killing the group after timeout.
// A nil stdin gives the command no input. With splitStdout, stdout is also kept on its own.
// after starts the timeout; nil means time.After.
func run(ctx context.Context, dir, command string, env []string, stdin []byte, timeout time.Duration, after func(time.Duration) <-chan time.Time, splitStdout bool) outcome {
	if after == nil {
		after = time.After
	}
	// tctx ends with cause DeadlineExceeded when the timeout fires or ctx's own deadline passes.
	tctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	expired := after(timeout)
	go func() {
		select {
		case <-expired:
			cancel(context.DeadlineExceeded)
		case <-tctx.Done():
		}
	}()

	cmd := exec.CommandContext(tctx, "sh", "-c", command)
	cmd.Dir = dir
	cmd.Env = env
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	buf := &tailBuffer{}
	var stdout *tailBuffer
	cmd.Stdout = buf
	cmd.Stderr = buf
	if splitStdout {
		stdout = &tailBuffer{}
		// Separate writers make exec copy stdout and stderr concurrently; tailBuffer locks.
		cmd.Stdout = io.MultiWriter(stdout, buf)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return host.KillGroup(cmd.Process.Pid) }
	cmd.WaitDelay = waitDelay

	if err := cmd.Start(); err != nil {
		// A deadline (the hook's or ctx's) that passed before or during Start is a timeout.
		if errors.Is(context.Cause(tctx), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return outcome{exitCode: -1, timedOut: true}
		}
		return outcome{exitCode: -1, tail: tail(fmt.Sprintf("start sh -c: %v", err))}
	}
	err := cmd.Wait()
	// Kill anything the hook left running in its group (e.g. backgrounded children).
	killErr := host.KillGroup(cmd.Process.Pid)

	out := outcome{tail: tail(buf.String())}
	if stdout != nil {
		out.stdout = stdout.String()
	}
	if errors.Is(context.Cause(tctx), context.DeadlineExceeded) && ctx.Err() == nil {
		out.exitCode = -1
		out.timedOut = true
		return out
	}
	var ee *exec.ExitError
	switch {
	case err == nil:
		out.exitCode = 0
	case errors.As(err, &ee):
		out.exitCode = ee.ExitCode()
	default:
		out.exitCode = -1
		out.tail = appendLine(out.tail, err.Error())
	}
	if killErr != nil {
		if out.exitCode == 0 {
			out.exitCode = -1
		}
		out.tail = appendLine(out.tail, fmt.Sprintf("kill leftover hook processes: %v", killErr))
	}
	return out
}

func appendLine(s, line string) string {
	if s == "" {
		return tail(line)
	}
	return tail(s + "\n" + line)
}

// tail returns the last tailLines lines of s, at most tailBytes bytes, without trailing
// whitespace.
func tail(s string) string {
	s = strings.TrimRight(s, " \t\r\n")
	lines := strings.Split(s, "\n")
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	s = strings.Join(lines, "\n")
	if len(s) > tailBytes {
		s = s[len(s)-tailBytes:]
	}
	return s
}

// tailBuffer keeps the last keepBytes bytes written to it. It is safe for concurrent writes.
type tailBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if len(t.b) > keepBytes {
		t.b = append([]byte(nil), t.b[len(t.b)-keepBytes:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}
