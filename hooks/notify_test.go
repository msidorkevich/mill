package hooks_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const notifyScript = "examples/notify.sh"

func notifyRequireJQ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq not found on PATH")
	}
}

// notifyRun runs the script as `sh <script>` (see writeHook in internal/hook/forge_test.go
// for why it is not exec'd) with stdin and a minimal environment plus env.
func notifyRun(t *testing.T, stdin string, env ...string) (string, int) {
	t.Helper()
	script := embeddedScriptFile(t, notifyScript)
	cmd := exec.Command("sh", script)
	cmd.Dir = t.TempDir()
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir()}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	out, err := cmd.CombinedOutput()
	if err != nil {
		ee, ok := err.(*exec.ExitError)
		if !ok {
			t.Fatalf("run %s: %v", script, err)
		}
		return string(out), ee.ExitCode()
	}
	return string(out), 0
}

const (
	notifyBlocked = `{"schema":"mill/hook@1","event":"blocked","goal_id":"g1","task_id":"g1/a","title":"Add the cache",` +
		`"status":"blocked","reason":"gate failed:\nmake check"}`
	notifyNeedsYou = `{"schema":"mill/hook@1","event":"needs_you","goal_id":"g1","task_id":"",` +
		`"item":{"kind":"plan","text":"plan of g1 awaits approval","command":"mill plan approve g1","key":"plan:g1"}}`
)

func TestNotifyAppendsOneLinePerRunToFile(t *testing.T) {
	t.Parallel()
	notifyRequireJQ(t)
	file := filepath.Join(t.TempDir(), "notify.log")
	for _, doc := range []string{notifyBlocked, notifyNeedsYou} {
		if out, code := notifyRun(t, doc, "MILL_NOTIFY_FILE="+file); code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	want := "mill: blocked g1/a: Add the cache (blocked: gate failed: make check)\n" +
		"mill: needs you: plan of g1 awaits approval -> mill plan approve g1\n"
	if string(b) != want {
		t.Errorf("file =\n%q\nwant\n%q", b, want)
	}
}

func TestNotifyEventEnvOverridesDocumentEvent(t *testing.T) {
	t.Parallel()
	notifyRequireJQ(t)
	file := filepath.Join(t.TempDir(), "notify.log")
	doc := `{"event":"x","goal_id":"g1","task_id":"g1/b","title":"T","status":"landed"}`
	if out, code := notifyRun(t, doc, "MILL_NOTIFY_FILE="+file, "MILL_HOOK_EVENT=landed"); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := "mill: landed g1/b: T (landed)\n"; string(b) != want {
		t.Errorf("file = %q, want %q", b, want)
	}
}

func TestNotifyPostsTextBodyToURL(t *testing.T) {
	t.Parallel()
	notifyRequireJQ(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not found on PATH")
	}
	var mu sync.Mutex
	var bodies []map[string]any
	var ctypes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			http.Error(w, "not JSON", http.StatusBadRequest)
			return
		}
		mu.Lock()
		bodies = append(bodies, m)
		ctypes = append(ctypes, r.Method+" "+r.Header.Get("Content-Type"))
		mu.Unlock()
		io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "notify.log")

	if out, code := notifyRun(t, notifyNeedsYou, "MILL_NOTIFY_URL="+srv.URL, "MILL_NOTIFY_FILE="+file); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	mu.Lock()
	defer mu.Unlock()
	want := map[string]any{"text": "mill: needs you: plan of g1 awaits approval -> mill plan approve g1"}
	if len(bodies) != 1 || len(bodies[0]) != 1 || bodies[0]["text"] != want["text"] {
		t.Fatalf("bodies = %v, want one %v", bodies, want)
	}
	if ctypes[0] != "POST application/json" {
		t.Errorf("request = %q, want a JSON POST", ctypes[0])
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the line was also written to MILL_NOTIFY_FILE; the URL takes precedence")
	}
}

func TestNotifyFailsWhenThePostFails(t *testing.T) {
	t.Parallel()
	notifyRequireJQ(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	out, code := notifyRun(t, notifyBlocked, "MILL_NOTIFY_URL="+srv.URL)
	if code == 0 || !strings.Contains(out, "POST to MILL_NOTIFY_URL failed") {
		t.Errorf("exit %d, output %q; want a failure naming the POST", code, out)
	}
}

func TestNotifyWithoutDestinationSaysWhatToSet(t *testing.T) {
	t.Parallel()
	out, code := notifyRun(t, notifyBlocked)
	if code == 0 || !strings.Contains(out, "set MILL_NOTIFY_URL") || !strings.Contains(out, "MILL_NOTIFY_FILE") {
		t.Errorf("exit %d, output %q; want a failure saying to set MILL_NOTIFY_URL or MILL_NOTIFY_FILE", code, out)
	}
}

func TestNotifyCheckPassesWithToolsPresent(t *testing.T) {
	t.Parallel()
	notifyRequireJQ(t)
	for _, env := range [][]string{{"MILL_HOOK_CHECK=1"}, {"MILL_HOOK_CHECK=1", "MILL_NOTIFY_URL=http://127.0.0.1:1/never"}} {
		if out, code := notifyRun(t, "", env...); code != 0 {
			t.Errorf("%v: exit %d: %s", env, code, out)
		}
	}
}

func TestNotifyCheckFailsWithoutJQ(t *testing.T) {
	t.Parallel()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	// A PATH holding only sh: jq is missing.
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	out, code := notifyRun(t, "", "PATH="+bin, "MILL_HOOK_CHECK=1")
	if code == 0 || !strings.Contains(out, "jq not found") {
		t.Errorf("exit %d, output %q; want a failure naming jq", code, out)
	}
}

func TestNotifyScriptPassesShellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not found on PATH")
	}
	cmd := exec.Command("shellcheck", "-s", "sh", notifyScript)
	cmd.Dir = embeddedScriptDir(t, notifyScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shellcheck -s sh %s: %v\n%s", notifyScript, err, out)
	}
}
