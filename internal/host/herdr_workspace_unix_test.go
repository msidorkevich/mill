//go:build unix

package host

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// wsTestList is a `herdr workspace list` response captured from real herdr.
const wsTestList = `{"id":"cli:workspace:list","result":{"type":"workspace_list","workspaces":[{"active_tab_id":"w8:t1","agent_status":"idle","focused":true,"label":"prj","number":1,"pane_count":3,"tab_count":2,"workspace_id":"w8"},{"active_tab_id":"wP:t1","agent_status":"unknown","focused":false,"label":"btop","number":2,"pane_count":1,"tab_count":1,"workspace_id":"wP"}]}}`

// wsTestBuffer is a bytes.Buffer safe for concurrent writes.
type wsTestBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *wsTestBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *wsTestBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// wsTestHerdr writes a fake herdr that logs its argv (one call per line), answers
// `workspace list` with list (a shell snippet) and `tab create` with the captured JSON, and
// runs the wrapper of `pane run` in the background. The host has env as HERDR_WORKSPACE_ID,
// name as host.workspace and out as its warning writer.
func wsTestHerdr(t *testing.T, list, env, name string) (h *Herdr, log string, out *wsTestBuffer) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "herdr.log")
	started := filepath.Join(dir, "started")
	t.Cleanup(func() { waitStartedGone(t, started) })
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + shQuote(log) + "\n" +
		"case \"$1 $2\" in\n" +
		"'workspace list') " + list + " ;;\n" +
		"'tab create') echo '" + realTabCreate + "' ;;\n" +
		"'pane run') " + testenv.PgrunPrefix() + " \"$4\" \"$5\" > /dev/null 2>&1 < /dev/null &\n" +
		"  echo \"$! $5\" >> " + shQuote(started) + " ;;\n" +
		"'tab close') echo '" + realTabClose + "' ;;\n" +
		"*) echo \"unexpected herdr call: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "herdr")
	testenv.WriteExecutable(t, bin, []byte(script))
	out = &wsTestBuffer{}
	return &Herdr{Bin: bin, Workspace: env, WorkspaceName: name, Out: out, Poll: 10 * time.Millisecond,
		StartTimeout: hangGuard, Grace: 500 * time.Millisecond, Pgrun: testenv.PgrunArgv()}, log, out
}

// wsTestRun starts a worker, kills it once its tab is recorded, waits for it and returns the tab file it
// recorded.
func wsTestRun(t *testing.T, h *Herdr) HerdrTab {
	t.Helper()
	dir := t.TempDir()
	logs := filepath.Join(dir, "logs")
	hd, err := h.Start(context.Background(), ProcSpec{Argv: []string{"/bin/sleep", sleepUntilKilled}, Dir: dir,
		Env: []string{"PATH=/usr/bin:/bin"}, StdoutPath: filepath.Join(dir, "out"), LogDir: logs})
	if err != nil {
		t.Fatal(err)
	}
	tabs, err := RecordedHerdrTabs(logs)
	if err != nil || len(tabs) != 1 {
		t.Fatalf("RecordedHerdrTabs = %+v, %v; want one tab", tabs, err)
	}
	if err := hd.Kill(); err != nil {
		t.Fatal(err)
	}
	waitHerdr(t, hd)
	return tabs[0]
}

// wsTestCreates returns the tab create calls in log.
func wsTestCreates(t *testing.T, log string) []string {
	t.Helper()
	var creates []string
	for _, c := range herdrLog(t, log) {
		if strings.HasPrefix(c, "tab create") {
			creates = append(creates, c)
		}
	}
	return creates
}

// wsTestCount returns how many calls in log equal call.
func wsTestCount(t *testing.T, log, call string) int {
	t.Helper()
	n := 0
	for _, c := range herdrLog(t, log) {
		if c == call {
			n++
		}
	}
	return n
}

func TestHerdrOpensTabsInConfiguredWorkspaceByLabel(t *testing.T) {
	t.Parallel()
	h, log, out := wsTestHerdr(t, "echo '"+wsTestList+"'", "w8", "btop")
	for range 2 {
		if tab := wsTestRun(t, h); tab.Workspace != "wP" {
			t.Fatalf("tab file workspace = %q, want the resolved id wP", tab.Workspace)
		}
	}
	creates := wsTestCreates(t, log)
	if len(creates) != 2 {
		t.Fatalf("tab creates = %q, want two", creates)
	}
	for _, c := range creates {
		if !strings.HasPrefix(c, "tab create --workspace wP --label ") {
			t.Fatalf("tab create = %q, want --workspace wP (label btop), not the env workspace w8", c)
		}
	}
	if n := wsTestCount(t, log, "workspace list"); n != 1 {
		t.Fatalf("workspace list ran %d times, want 1", n)
	}
	if out.String() != "" {
		t.Fatalf("warning = %q, want none", out.String())
	}
	id, source, err := h.ResolveWorkspace()
	if id != "wP" || source != `host.workspace "btop"` || err != nil {
		t.Fatalf("ResolveWorkspace = %q, %q, %v", id, source, err)
	}
}

func TestHerdrOpensTabsInConfiguredWorkspaceByID(t *testing.T) {
	t.Parallel()
	h, log, out := wsTestHerdr(t, "echo '"+wsTestList+"'", "", "wP")
	if tab := wsTestRun(t, h); tab.Workspace != "wP" {
		t.Fatalf("tab file workspace = %q, want wP", tab.Workspace)
	}
	if creates := wsTestCreates(t, log); len(creates) != 1 || !strings.HasPrefix(creates[0], "tab create --workspace wP --label ") {
		t.Fatalf("tab creates = %q, want --workspace wP", creates)
	}
	if out.String() != "" {
		t.Fatalf("warning = %q, want none", out.String())
	}
}

func TestHerdrFallsBackToEnvWorkspaceWhenNameMissing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, list, env, want string
	}{
		{"unknown name", "echo '" + wsTestList + "'", "w8", "tab create --workspace w8 --label "},
		{"list fails", "echo 'socket gone' >&2; exit 1", "w8", "tab create --workspace w8 --label "},
		{"list not JSON", "echo 'nope'", "w8", "tab create --workspace w8 --label "},
		{"no env workspace", "echo '" + wsTestList + "'", "", "tab create --label "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h, log, out := wsTestHerdr(t, tc.list, tc.env, "nosuch")
			for range 2 {
				if tab := wsTestRun(t, h); tab.Workspace != tc.env {
					t.Fatalf("tab file workspace = %q, want %q", tab.Workspace, tc.env)
				}
			}
			for _, c := range wsTestCreates(t, log) {
				if !strings.HasPrefix(c, tc.want) {
					t.Fatalf("tab create = %q, want prefix %q", c, tc.want)
				}
			}
			warn := out.String()
			if strings.Count(warn, "\n") != 1 || !strings.Contains(warn, `host.workspace "nosuch"`) ||
				!strings.Contains(warn, "set host.workspace") || !strings.Contains(warn, "instead") {
				t.Fatalf("warning = %q, want one line naming host.workspace and the fallback", warn)
			}
			if tc.env != "" && !strings.Contains(warn, "HERDR_WORKSPACE_ID workspace "+tc.env) {
				t.Fatalf("warning = %q, want the HERDR_WORKSPACE_ID fallback", warn)
			}
			if tc.env == "" && !strings.Contains(warn, "herdr's default workspace") {
				t.Fatalf("warning = %q, want herdr's default as the fallback", warn)
			}
			id, _, err := h.ResolveWorkspace()
			if id != tc.env || err == nil {
				t.Fatalf("ResolveWorkspace = %q, %v; want the fallback %q with an error", id, err, tc.env)
			}
		})
	}
}

func TestHerdrResolvesWorkspaceOnceForConcurrentTabs(t *testing.T) {
	t.Parallel()
	h, log, out := wsTestHerdr(t, "echo '"+wsTestList+"'", "w8", "prj-missing")
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() { wsTestRun(t, h) })
	}
	wg.Wait()
	if n := wsTestCount(t, log, "workspace list"); n != 1 {
		t.Fatalf("workspace list ran %d times, want 1", n)
	}
	if creates := wsTestCreates(t, log); len(creates) != 6 {
		t.Fatalf("tab creates = %q, want six", creates)
	}
	if n := strings.Count(out.String(), "\n"); n != 1 {
		t.Fatalf("warning = %q, want a single line", out.String())
	}
}

func TestSelectPassesWorkspaceSetting(t *testing.T) {
	t.Parallel()
	getenv, lookPath := selectEnv(map[string]string{"HERDR_ENV": "1", "HERDR_WORKSPACE_ID": "w8"}, "herdr")
	out := &bytes.Buffer{}
	h, _, err := Select("herdr", Settings{Workspace: "btop", Out: out}, getenv, lookPath)
	if err != nil {
		t.Fatal(err)
	}
	hd, ok := h.(*Herdr)
	if !ok || hd.WorkspaceName != "btop" || hd.Workspace != "w8" || hd.Out != out {
		t.Fatalf("Select = %+v, want WorkspaceName btop, Workspace w8 and Out set", h)
	}
	h, _, err = Select("herdr", Settings{}, getenv, lookPath)
	if err != nil {
		t.Fatal(err)
	}
	if hd := h.(*Herdr); hd.WorkspaceName != "" || hd.Workspace != "w8" {
		t.Fatalf("Select without host.workspace = %+v, want WorkspaceName \"\" and Workspace w8", hd)
	}
}
