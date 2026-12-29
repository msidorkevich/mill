//go:build unix

package host

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// defaultHerdrCallTimeout bounds each herdr call when Herdr.CallTimeout is unset: a herdr
// whose server does not answer must not block a start or a close for ever.
const defaultHerdrCallTimeout = 2 * time.Minute

// herdrWaitDelay is how long a herdr call waits, once its process group was killed, for its
// output to close before Wait gives up on it.
const herdrWaitDelay = 5 * time.Second

// Herdr runs each worker in its own new herdr tab in the operator's workspace (HO3). The
// tab only shows the worker: stdout, stderr, the pid and the exit code all go through files
// written by a wrapper script, so results never depend on the tab.
type Herdr struct {
	Bin       string // herdr binary; "herdr" resolves on PATH
	Workspace string // herdr workspace id for worker tabs (HERDR_WORKSPACE_ID); "" = herdr's default
	// WorkspaceName is the configured workspace (host.workspace), a label or an id; "" =
	// Workspace. ResolveWorkspace turns it into the id worker tabs open in.
	WorkspaceName string
	Poll          time.Duration // how often pid and exit files are polled
	StartTimeout  time.Duration // how long Start waits for the pid file
	Grace         time.Duration // how long Wait waits for the exit file once the wrapper is gone
	// CallTimeout bounds each herdr call (workspace list, tab create, pane run, tab close);
	// 0 = defaultHerdrCallTimeout.
	CallTimeout time.Duration
	// Pgrun is the argv prefix that runs a command as the leader of a new process group, in
	// place; empty = the running mill binary with `__pgrun --`.
	Pgrun []string
	// KeepFailed is how long the tab of a failed worker (non-zero exit or lost attempt)
	// stays open after Wait; 0 = close at once. Successful and killed workers always close
	// at once. The delayed close needs this process to still be running.
	KeepFailed time.Duration
	// AfterFunc schedules the delayed close; nil = time.AfterFunc.
	AfterFunc func(time.Duration, func())
	// Errors receives errors of delayed closes; nil = os.Stderr. It must be safe for
	// concurrent use.
	Errors io.Writer
	// Out receives the warning when WorkspaceName cannot be resolved; nil = os.Stderr.
	Out io.Writer

	resolveMu   sync.Mutex // guards the resolved* fields: tabs start concurrently
	resolved    bool       // the workspace list answered or failed for good
	resolvedID  string
	resolvedSrc string
	resolvedErr error
	warnOnce    sync.Once
}

// NewHerdr returns the herdr host using the herdr binary on PATH and the workspace in
// HERDR_WORKSPACE_ID.
func NewHerdr() *Herdr {
	return &Herdr{Bin: "herdr", Workspace: os.Getenv("HERDR_WORKSPACE_ID"), Poll: 50 * time.Millisecond, StartTimeout: 30 * time.Second, Grace: 2 * time.Second}
}

// Name implements Host.
func (*Herdr) Name() string { return "herdr" }

func (h *Herdr) grace() time.Duration { return orDefault(h.Grace, defaultGrace) }

func (h *Herdr) poll() time.Duration { return orDefault(h.Poll, defaultPoll) }

func (h *Herdr) startTimeout() time.Duration { return orDefault(h.StartTimeout, defaultStartTimeout) }

// pgrun returns the argv prefix that starts the worker in a new process group.
func (h *Herdr) pgrun() ([]string, error) { return pgrunPrefix("herdr", h.Pgrun) }

func (h *Herdr) callTimeout() time.Duration {
	return orDefault(h.CallTimeout, defaultHerdrCallTimeout)
}

// herdrContext runs the herdr binary and returns its stdout. A failure includes herdr's
// stderr and is a host failure (ErrHost): herdr or its server does not work, whatever the
// worker does. A call stopped because ctx is done is not a host failure.
func (h *Herdr) herdrContext(ctx context.Context, args ...string) ([]byte, error) {
	stdout, stderr, err := herdrCall(ctx, h.Bin, h.callTimeout(), args...)
	if err != nil {
		if errors.Is(err, ErrHost) || ctx.Err() != nil {
			return nil, err
		}
		return nil, hostFailure(fmt.Errorf("herdr host: %s %s: %w: %s", h.Bin, strings.Join(args, " "), err, strings.TrimSpace(string(stderr))))
	}
	return stdout, nil
}

// herdrCall runs bin with args, bounded by timeout and stopped when ctx is done. herdr runs
// in its own process group, killed whole on timeout or cancel, so nothing it started outlives
// the call. A timeout returns a host failure naming the herdr command and the timeout; a done
// ctx returns an error wrapping ctx's error.
func herdrCall(ctx context.Context, bin string, timeout time.Duration, args ...string) (stdout, stderr []byte, err error) {
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return KillGroup(cmd.Process.Pid) }
	cmd.WaitDelay = herdrWaitDelay
	err = cmd.Run()
	if err == nil {
		return out.Bytes(), errb.Bytes(), nil
	}
	name := "herdr " + herdrCommand(args)
	switch {
	case ctx.Err() != nil:
		return out.Bytes(), errb.Bytes(), fmt.Errorf("herdr host: %s stopped: %w", name, ctx.Err())
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		return out.Bytes(), errb.Bytes(), hostFailure(fmt.Errorf("herdr host: %s did not answer within %v; check the herdr server: %w", name, timeout, context.DeadlineExceeded))
	}
	return out.Bytes(), errb.Bytes(), err
}

// herdrCommand names the herdr subcommand args run, e.g. "tab create".
func herdrCommand(args []string) string {
	if len(args) > 2 {
		args = args[:2]
	}
	return strings.Join(args, " ")
}

// ResolveWorkspace returns the id of the herdr workspace worker tabs open in and where it
// came from. With WorkspaceName unset it is Workspace (HERDR_WORKSPACE_ID). Otherwise it is
// the workspace whose label, else whose id, equals WorkspaceName in `herdr workspace list`.
// When that fails, it returns Workspace with an error saying so. The list runs at most once
// per Herdr; later calls return the first result.
func (h *Herdr) ResolveWorkspace() (id, source string, err error) {
	return h.resolveWorkspaceContext(context.Background())
}

// resolveWorkspaceContext is ResolveWorkspace with the list stopped when ctx is done. A list
// stopped that way is not remembered: the next call lists again.
func (h *Herdr) resolveWorkspaceContext(ctx context.Context) (id, source string, err error) {
	if h.WorkspaceName == "" {
		return h.Workspace, "HERDR_WORKSPACE_ID", nil
	}
	h.resolveMu.Lock()
	defer h.resolveMu.Unlock()
	if !h.resolved {
		id, source, err := h.resolveWorkspace(ctx)
		if ctx.Err() != nil {
			return id, source, err
		}
		h.resolved, h.resolvedID, h.resolvedSrc, h.resolvedErr = true, id, source, err
	}
	return h.resolvedID, h.resolvedSrc, h.resolvedErr
}

func (h *Herdr) resolveWorkspace(ctx context.Context) (id, source string, err error) {
	name := h.WorkspaceName
	source = fmt.Sprintf("host.workspace %q", name)
	fallback := "herdr's default workspace"
	if h.Workspace != "" {
		fallback = fmt.Sprintf("the HERDR_WORKSPACE_ID workspace %s", h.Workspace)
	}
	fail := func(what string) (string, string, error) {
		return h.Workspace, "HERDR_WORKSPACE_ID", fmt.Errorf("herdr host: %s; worker tabs open in %s instead: set host.workspace to the label or id of a workspace in `herdr workspace list`", what, fallback)
	}
	out, err := h.herdrContext(ctx, "workspace", "list")
	if err != nil {
		return fail(fmt.Sprintf("resolve %s: %v", source, err))
	}
	list, err := parseWorkspaceList(out)
	if err != nil {
		return fail(fmt.Sprintf("resolve %s: %v", source, err))
	}
	for _, w := range list {
		if w.Label == name && w.ID != "" {
			return w.ID, source, nil
		}
	}
	for _, w := range list {
		if w.ID == name {
			return w.ID, source, nil
		}
	}
	labels := make([]string, 0, len(list))
	for _, w := range list {
		labels = append(labels, fmt.Sprintf("%q (%s)", w.Label, w.ID))
	}
	return fail(fmt.Sprintf("%s matches no workspace label or id (herdr has %s)", source, strings.Join(labels, ", ")))
}

// herdrWorkspace is one workspace in herdr's workspace list response.
type herdrWorkspace struct {
	ID    string `json:"workspace_id"`
	Label string `json:"label"`
}

// parseWorkspaceList returns the workspaces in herdr's workspace list response. It accepts
// the list under .result.workspaces, .workspaces or as a top-level array.
func parseWorkspaceList(out []byte) ([]herdrWorkspace, error) {
	var resp struct {
		Result struct {
			Workspaces []herdrWorkspace `json:"workspaces"`
		} `json:"result"`
		Workspaces []herdrWorkspace `json:"workspaces"`
	}
	bad := fmt.Errorf("workspace list returned %q, not JSON with .result.workspaces[].workspace_id: check the herdr version", strings.TrimSpace(string(out)))
	trimmed := bytes.TrimSpace(out)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var list []herdrWorkspace
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, bad
		}
		return list, nil
	}
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, bad
	}
	switch {
	case resp.Result.Workspaces != nil:
		return resp.Result.Workspaces, nil
	case resp.Workspaces != nil:
		return resp.Workspaces, nil
	}
	return nil, bad
}

// workspace returns the resolved workspace id for a tab and writes the fallback warning to
// Out once. It fails only when ctx is done.
func (h *Herdr) workspace(ctx context.Context) (string, error) {
	id, _, err := h.resolveWorkspaceContext(ctx)
	if cerr := ctx.Err(); cerr != nil {
		return "", fmt.Errorf("herdr host: resolve the workspace for a worker tab: %w", cerr)
	}
	if err != nil {
		h.warnOnce.Do(func() {
			var out io.Writer = os.Stderr
			if h.Out != nil {
				out = h.Out
			}
			fmt.Fprintf(out, "warning: %v\n", err)
		})
	}
	return id, nil
}

// herdrHandle is a worker running in a herdr tab.
type herdrHandle struct{ *wrapperHandle }

// Wait implements Handle. A worker whose pane was closed from outside (the wrapper died
// without writing its exit file while nobody cancelled the run) ended through a host failure.
func (h *herdrHandle) Wait() (Exit, error) {
	ex, err := h.wrapperHandle.Wait()
	if err != nil && ex.Signaled && ex.Code == -1 && h.ctx.Err() == nil {
		err = hostFailure(err)
	}
	return ex, err
}

// Start implements Host.
func (h *Herdr) Start(ctx context.Context, spec ProcSpec) (Handle, error) {
	cfg := wrapperConfig{poll: h.poll(), startTimeout: h.startTimeout(), grace: h.grace(), pgrun: h.Pgrun,
		keepFailed: h.KeepFailed, afterFunc: h.AfterFunc, errors: h.Errors}
	hd, err := startWrapped(ctx, herdrTerminal{h}, cfg, spec)
	if err != nil {
		return nil, err
	}
	return &herdrHandle{hd}, nil
}

// herdrTerminal opens worker windows as herdr tabs.
type herdrTerminal struct{ h *Herdr }

func (herdrTerminal) kind() string { return "herdr" }

// open creates a tab, records it in the tab file and runs argv in the tab's root pane.
// Every herdr call runs under ctx; a tab created before ctx is done is closed again.
func (t herdrTerminal) open(ctx context.Context, label, dir string, argv []string, record string) (window, error) {
	// Each worker gets its own tab, never --focus: the operator's focus stays where it is.
	ws, err := t.h.workspace(ctx)
	if err != nil {
		return nil, err
	}
	args := []string{"tab", "create"}
	if ws != "" {
		args = append(args, "--workspace", ws)
	}
	args = append(args, "--label", label, "--cwd", dir)
	out, err := t.h.herdrContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	pane, tab, err := parseTabCreate(out)
	if err != nil {
		return nil, err
	}
	w := &herdrWindow{host: t.h, tab: tab, file: record}
	// The tab file lets crash recovery close a tab a killed mill left open; the mill pid
	// tells recovery whether the mill that started the worker is still running.
	if err := writeTabFile(record, HerdrTab{Tab: tab, Workspace: ws, MillPID: os.Getpid()}); err != nil {
		return nil, errors.Join(err, w.close())
	}
	if _, err := t.h.herdrContext(ctx, append([]string{"pane", "run", pane}, argv...)...); err != nil {
		return nil, errors.Join(err, w.close())
	}
	return w, nil
}

// herdrWindow is a worker's herdr tab and the tab file recording it.
type herdrWindow struct {
	host *Herdr
	tab  string
	file string
}

// close closes the tab. A closed tab's tab file goes with it, so recovery never closes a
// later tab that reuses its id. The close runs under a fresh context bounded by CallTimeout:
// it also closes the tab of a start that was cancelled.
func (w *herdrWindow) close() error {
	if _, err := w.host.herdrContext(context.Background(), "tab", "close", w.tab); err != nil {
		return err
	}
	if err := os.Remove(w.file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("herdr host: remove tab file of closed tab %s: %w; delete it by hand", w.tab, err)
	}
	return nil
}

// exists reports true: herdr is not asked, a closed tab kills the wrapper running in it.
func (*herdrWindow) exists() (bool, error) { return true, nil }

func (w *herdrWindow) String() string { return "herdr tab " + w.tab }

// parseTabCreate returns the root pane id and the tab id from herdr's tab create response.
func parseTabCreate(out []byte) (pane, tab string, err error) {
	var resp struct {
		Result struct {
			RootPane struct {
				PaneID string `json:"pane_id"`
			} `json:"root_pane"`
			Tab struct {
				TabID string `json:"tab_id"`
			} `json:"tab"`
		} `json:"result"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return "", "", fmt.Errorf("herdr host: tab create returned %q, not JSON with .result.root_pane.pane_id: check the herdr version", strings.TrimSpace(string(out)))
	}
	if resp.Result.RootPane.PaneID == "" {
		return "", "", fmt.Errorf("herdr host: tab create returned no .result.root_pane.pane_id in %q: check the herdr version", strings.TrimSpace(string(out)))
	}
	if resp.Result.Tab.TabID == "" {
		return "", "", fmt.Errorf("herdr host: tab create returned no .result.tab.tab_id in %q: check the herdr version", strings.TrimSpace(string(out)))
	}
	return resp.Result.RootPane.PaneID, resp.Result.Tab.TabID, nil
}

// HerdrTab is a worker tab recorded in a herdr-*.tab file next to the wrapper's files.
type HerdrTab struct {
	Tab       string `json:"tab"`
	Workspace string `json:"workspace"` // "" = herdr's default workspace
	// MillPID is the pid of the mill process that started the worker; 0 = not recorded
	// (tab files written before mill recorded it).
	MillPID int `json:"mill_pid,omitempty"`
	// Bin is the herdr binary CloseHerdrTab runs; "" resolves "herdr" on PATH. It is not
	// recorded: the caller sets it the way it selects the herdr host.
	Bin string `json:"-"`
	// File is the herdr-*.tab file the tab was read from.
	File string `json:"-"`
}

// writeTabFile records t in path as JSON {"tab": ..., "workspace": ..., "mill_pid": ...}.
func writeTabFile(path string, t HerdrTab) error {
	b, err := json.Marshal(t)
	if err != nil {
		return fmt.Errorf("herdr host: tab file %s: %w", path, err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("herdr host: write tab file %s: %w; the worker's tab was closed", path, err)
	}
	return nil
}

// RecordedHerdrTabs returns the tabs recorded in every herdr-*.tab file in dir, in file name
// order. A missing dir holds none.
func RecordedHerdrTabs(dir string) ([]HerdrTab, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("herdr host: read recorded tabs in %s: %w", dir, err)
	}
	var tabs []HerdrTab
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasPrefix(name, "herdr-") || !strings.HasSuffix(name, ".tab") {
			continue
		}
		path := filepath.Join(dir, name)
		b, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("herdr host: read tab file %s: %w", path, err)
		}
		var t HerdrTab
		if err := json.Unmarshal(b, &t); err != nil || t.Tab == "" {
			return nil, fmt.Errorf("herdr host: tab file %s holds %q, not {\"tab\": ..., \"workspace\": ...}: close the tab by hand and delete the file", path, strings.TrimSpace(string(b)))
		}
		t.File = path
		tabs = append(tabs, t)
	}
	return tabs, nil
}

// CloseHerdrTab runs `herdr tab close <tab>`. It returns closed=false and no error when herdr
// is not installed or reports that the tab does not exist (it was already closed).
func CloseHerdrTab(t HerdrTab) (closed bool, err error) {
	bin := t.Bin
	if bin == "" {
		if bin, err = exec.LookPath("herdr"); err != nil {
			return false, nil
		}
	}
	stdout, stderr, err := herdrCall(context.Background(), bin, defaultHerdrCallTimeout, "tab", "close", t.Tab)
	if err != nil {
		if errors.Is(err, ErrHost) {
			return false, fmt.Errorf("%w; close herdr tab %s by hand", err, t.Tab)
		}
		if errors.Is(err, exec.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		msg := strings.TrimSpace(string(stderr) + " " + string(stdout))
		if tabMissing(msg) {
			return false, nil
		}
		return false, fmt.Errorf("herdr host: %s tab close %s: %w: %s; close herdr tab %s by hand", bin, t.Tab, err, msg, t.Tab)
	}
	return true, nil
}

// tabMissing reports whether herdr's output says the tab does not exist.
func tabMissing(msg string) bool {
	m := strings.ToLower(msg)
	for _, s := range []string{"not found", "not_found", "no such", "does not exist", "doesn't exist", "unknown tab"} {
		if strings.Contains(m, s) {
			return true
		}
	}
	return false
}

// checkStatus asks the herdr server for its workspaces: a cheap call that fails when the
// server does not answer.
func (h *Herdr) checkStatus(ctx context.Context) error {
	_, err := h.herdrContext(ctx, "workspace", "list")
	return err
}
