package hooks_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

const fjScript = "forgejo/pr.sh"

// fjRequest is one request the fake Forgejo API received.
type fjRequest struct {
	Method string
	Path   string
	Auth   string
}

// fjServer is a fake Forgejo API (under /api/v1) for one repository.
type fjServer struct {
	t     *testing.T
	owner string
	repo  string
	srv   *httptest.Server

	mu       sync.Mutex
	wantAuth string
	// repoStatus, when set, answers GET /repos/{owner}/{repo} with this error status.
	repoStatus int
	requests   []fjRequest
}

func fjNewServer(t *testing.T, owner, repo string) *fjServer {
	t.Helper()
	s := &fjServer{t: t, owner: owner, repo: repo, wantAuth: "token test-token"}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *fjServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, fjRequest{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization")})
	w.Header().Set("Content-Type", "application/json")
	answer := func(code int, v any) {
		w.WriteHeader(code)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			s.t.Errorf("encode answer: %v", err)
		}
	}
	if r.Header.Get("Authorization") != s.wantAuth {
		answer(http.StatusUnauthorized, map[string]any{"message": "user does not exist [uid: 0, name: ]"})
		return
	}
	repoPath := fmt.Sprintf("/api/v1/repos/%s/%s", s.owner, s.repo)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == repoPath:
		if s.repoStatus != 0 {
			answer(s.repoStatus, map[string]any{"message": "The target couldn't be found."})
			return
		}
		answer(http.StatusOK, map[string]any{"full_name": s.owner + "/" + s.repo, "default_branch": "main"})
	default:
		answer(http.StatusNotFound, map[string]any{"message": "not found: " + r.Method + " " + r.URL.Path})
	}
}

// fjLocked runs f with the server's mutex held: tests set scripted state through it.
func (s *fjServer) fjLocked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *fjServer) recorded() []fjRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fjRequest(nil), s.requests...)
}

// fjRequireTools skips the test when the script's tools are not installed.
func fjRequireTools(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"sh", "git", "curl", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found on PATH: the Forgejo hook tests need sh, git, curl and jq", tool)
		}
	}
}

// fjResult is the outcome of one hook run.
type fjResult struct {
	Stdout, Stderr string
	Code           int
}

// fjRunHook runs the script with stdin, a minimal environment plus env, in dir. A later PATH in
// env overrides the default one.
func fjRunHook(t *testing.T, dir, stdin string, env ...string) fjResult {
	t.Helper()
	script := embeddedScriptFile(t, fjScript)
	cmd := exec.Command("sh", script)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"TMPDIR=" + t.TempDir(),
		"GIT_CONFIG_NOSYSTEM=1",
	}, env...)
	cmd.Stdin = strings.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	res := fjResult{}
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run %s: %v", script, err)
		}
		res.Code = exitErr.ExitCode()
	}
	res.Stdout, res.Stderr = stdout.String(), stderr.String()
	return res
}

// fjInput builds a mill/hook@1 document; extra fields override the defaults.
func fjInput(t *testing.T, extra map[string]any) string {
	t.Helper()
	doc := map[string]any{
		"schema":        "mill/hook@1",
		"event":         "publish",
		"goal_id":       "g1",
		"task_id":       "g1/feature",
		"title":         "Add the feature",
		"description":   "Implements the feature.",
		"review_branch": "mill/g1/feature",
		"base_branch":   "main",
		"head_sha":      "0123456789abcdef0123456789abcdef01234567",
		"remote":        "origin",
		"remote_url":    "https://forge.example/acme/widgets.git",
	}
	for k, v := range extra {
		doc[k] = v
	}
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// fjEnv points the hook at the fake server with the token it accepts.
func fjEnv(s *fjServer) []string {
	return []string{"MILL_FORGEJO_API=" + s.srv.URL + "/api/v1", "FORGEJO_TOKEN=test-token"}
}

// fjGitRepo makes a temporary git repository whose origin is url.
func fjGitRepo(t *testing.T, url string) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", url}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "HOME="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	return dir
}

// fjExpectCheckOK fails the test unless the check run succeeded.
func fjExpectCheckOK(t *testing.T, res fjResult) {
	t.Helper()
	if res.Code != 0 || !strings.Contains(res.Stdout, "forgejo hook: ok") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 0 and ok", res.Code, res.Stdout, res.Stderr)
	}
}

func TestForgejoScriptUsesOnlyGitCurlAndJq(t *testing.T) {
	src := string(embeddedScript(t, fjScript))
	if !strings.HasPrefix(src, "#!/bin/sh\n") {
		t.Fatalf("%s must start with #!/bin/sh", fjScript)
	}
	for _, forbidden := range []string{"tea ", "gh ", "python", "perl", "node ", "wget", "ruby"} {
		for _, line := range strings.Split(src, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, forbidden) {
				t.Errorf("%s uses %q: only sh, git, curl and jq are allowed: %s", fjScript, forbidden, line)
			}
		}
	}
}

func TestForgejoScriptPassesShellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not found on PATH")
	}
	cmd := exec.Command("shellcheck", "-s", "sh", fjScript)
	cmd.Dir = embeddedScriptDir(t, fjScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shellcheck -s sh %s: %v\n%s", fjScript, err, out)
	}
}

// fjFakeAnsweringCurl writes a curl first on PATH that records the URL it was asked for in a
// file and answers 200 with the repository acme/widgets, without any network. It returns the
// PATH value and the file.
func fjFakeAnsweringCurl(t *testing.T) (path, urlLog string) {
	t.Helper()
	bin := t.TempDir()
	urlLog = filepath.Join(t.TempDir(), "curl-url")
	fake := fmt.Sprintf(`#!/bin/sh
cat >/dev/null
out=""
url=""
while [ $# -gt 0 ]; do
	case $1 in
	-o) out=$2; shift ;;
	-K | -w | -X | -H | --data-binary) shift ;;
	-*) ;;
	*) url=$1 ;;
	esac
	shift
done
printf '%%s\n' "$url" >>'%s'
printf '{"full_name":"acme/widgets"}' >"$out"
printf 200
`, urlLog)
	testenv.WriteExecutable(t, filepath.Join(bin, "curl"), []byte(fake))
	return "PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), urlLog
}

func TestForgejoDerivesAPIBaseAndRepoFromRemote(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct{ remote, wantURL string }{
		{"https://forge.example/acme/widgets.git", "https://forge.example/api/v1/repos/acme/widgets"},
		{"https://forge.example/acme/widgets", "https://forge.example/api/v1/repos/acme/widgets"},
		{"https://alice@forge.example/acme/widgets.git", "https://forge.example/api/v1/repos/acme/widgets"},
		{"https://forge.example:3000/acme/widgets.git", "https://forge.example:3000/api/v1/repos/acme/widgets"},
		{"git@forge.example:acme/widgets.git", "https://forge.example/api/v1/repos/acme/widgets"},
		{"git@forge.example:acme/widgets", "https://forge.example/api/v1/repos/acme/widgets"},
		{"ssh://git@forge.example:222/acme/widgets.git", "https://forge.example/api/v1/repos/acme/widgets"},
		{"ssh://git@forge.example/acme/widgets.git", "https://forge.example/api/v1/repos/acme/widgets"},
	} {
		t.Run(tc.remote, func(t *testing.T) {
			path, urlLog := fjFakeAnsweringCurl(t)
			dir := fjGitRepo(t, tc.remote)
			res := fjRunHook(t, dir, "", path, "FORGEJO_TOKEN=test-token", "MILL_HOOK_CHECK=1")
			fjExpectCheckOK(t, res)
			data, err := os.ReadFile(urlLog)
			if err != nil {
				t.Fatalf("fake curl was not run: %v", err)
			}
			if got := strings.TrimSpace(string(data)); got != tc.wantURL {
				t.Fatalf("requested %q, want %q", got, tc.wantURL)
			}
		})
	}
}

func TestForgejoRemoteURLOfTheDocumentWinsOverOrigin(t *testing.T) {
	fjRequireTools(t)
	path, urlLog := fjFakeAnsweringCurl(t)
	dir := fjGitRepo(t, "git@other.example:someone/else.git")
	stdin := `{"remote_url": "git@forge.example:acme/widgets.git"}`
	fjExpectCheckOK(t, fjRunHook(t, dir, stdin, path, "FORGEJO_TOKEN=test-token", "MILL_HOOK_CHECK=1"))
	data, err := os.ReadFile(urlLog)
	if err != nil {
		t.Fatalf("fake curl was not run: %v", err)
	}
	if got, want := strings.TrimSpace(string(data)), "https://forge.example/api/v1/repos/acme/widgets"; got != want {
		t.Fatalf("requested %q, want %q", got, want)
	}
}

func TestForgejoUnparseableRemoteFailsWithTheAcceptedForms(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	dir := fjGitRepo(t, "https://forge.example/widgets")
	res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code != 1 || !strings.Contains(res.Stderr, "forgejo hook: cannot parse") ||
		!strings.Contains(res.Stderr, "https://forge.example/widgets") {
		t.Fatalf("exit %d, stderr %q; want 1 naming the remote URL", res.Code, res.Stderr)
	}
	if reqs := s.recorded(); len(reqs) != 0 {
		t.Fatalf("requests = %+v, want none", reqs)
	}
}

func TestForgejoAPIOverrideReplacesDerivedBaseAndKeepsRepoFromRemote(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	dir := fjGitRepo(t, "ssh://git@forge.example:222/acme/widgets.git")
	// A trailing slash on the override is dropped.
	res := fjRunHook(t, dir, "", "MILL_FORGEJO_API="+s.srv.URL+"/api/v1/", "FORGEJO_TOKEN=test-token", "MILL_HOOK_CHECK=1")
	fjExpectCheckOK(t, res)
	reqs := s.recorded()
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/repos/acme/widgets" {
		t.Fatalf("requests = %+v, want GET /api/v1/repos/acme/widgets on the override", reqs)
	}
}

func TestForgejoHookKeepsTokenOffCurlArgs(t *testing.T) {
	fjRequireTools(t)
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	const token = `s3cr3t-"tok\en`
	// A fake curl first on PATH: records each argument on its own line, then runs the real one.
	bin := t.TempDir()
	argLog := filepath.Join(t.TempDir(), "curl-args")
	fake := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\" >>'%s'; done\nexec '%s' \"$@\"\n", argLog, realCurl)
	testenv.WriteExecutable(t, filepath.Join(bin, "curl"), []byte(fake))
	s := fjNewServer(t, "acme", "widgets")
	s.fjLocked(func() { s.wantAuth = "token " + token })
	dir := fjGitRepo(t, "git@forge.example:acme/widgets.git")
	res := fjRunHook(t, dir, "",
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"MILL_FORGEJO_API="+s.srv.URL+"/api/v1",
		"FORGEJO_TOKEN="+token,
		"MILL_HOOK_CHECK=1")
	fjExpectCheckOK(t, res)

	data, err := os.ReadFile(argLog)
	if err != nil {
		t.Fatalf("fake curl was not run: %v", err)
	}
	for _, arg := range strings.Split(string(data), "\n") {
		if strings.Contains(arg, "s3cr3t") {
			t.Errorf("curl argument %q contains the token", arg)
		}
	}
	reqs := s.recorded()
	if len(reqs) != 1 || reqs[0].Auth != "token "+token {
		t.Fatalf("requests = %+v, want one with Authorization: token <FORGEJO_TOKEN>", reqs)
	}
}

func TestForgejoMissingTokenFailsWithWhatToSet(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		name  string
		stdin string
		env   []string
	}{
		{"hook", fjInput(t, nil), nil},
		{"check", "", []string{"MILL_HOOK_CHECK=1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			dir := fjGitRepo(t, "git@forge.example:acme/widgets.git")
			res := fjRunHook(t, dir, tc.stdin, append([]string{"MILL_FORGEJO_API=" + s.srv.URL + "/api/v1"}, tc.env...)...)
			if res.Code != 1 || !strings.HasPrefix(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, "set FORGEJO_TOKEN") {
				t.Fatalf("exit %d, stderr %q; want 1 and a forgejo hook message naming FORGEJO_TOKEN", res.Code, res.Stderr)
			}
			if reqs := s.recorded(); len(reqs) != 0 {
				t.Fatalf("requests = %+v without a token, want none", reqs)
			}
		})
	}
}

func TestForgejoHTTPErrorReportsStatusAndMessage(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	dir := fjGitRepo(t, "https://forge.example/acme/widgets.git")
	res := fjRunHook(t, dir, "", "MILL_FORGEJO_API="+s.srv.URL+"/api/v1", "FORGEJO_TOKEN=wrong", "MILL_HOOK_CHECK=1")
	if res.Code != 1 {
		t.Fatalf("exit %d with a bad token, want 1", res.Code)
	}
	for _, want := range []string{"forgejo hook: ", "HTTP 401", "user does not exist", "FORGEJO_TOKEN"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

func TestForgejoCheckModeSucceedsWithRepositoryAccess(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	dir := fjGitRepo(t, "https://forge.example/acme/widgets.git")
	res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1")...)
	fjExpectCheckOK(t, res)
	if !strings.Contains(res.Stdout, "acme/widgets") {
		t.Errorf("stdout = %q, want the repository named", res.Stdout)
	}
	reqs := s.recorded()
	if len(reqs) != 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/repos/acme/widgets" {
		t.Fatalf("requests = %+v, want only GET /api/v1/repos/acme/widgets", reqs)
	}
}

func TestForgejoCheckModeFailsWithWhatToGrantWhenRepositoryIsRefused(t *testing.T) {
	fjRequireTools(t)
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.repoStatus = code })
			dir := fjGitRepo(t, "git@forge.example:acme/widgets.git")
			res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1")...)
			if res.Code != 1 {
				t.Fatalf("exit %d without repository access, want 1\nstdout: %s", res.Code, res.Stdout)
			}
			for _, want := range []string{"forgejo hook: ", fmt.Sprintf("HTTP %d", code), "The target couldn't be found.", "read:repository", "acme/widgets"} {
				if !strings.Contains(res.Stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
				}
			}
		})
	}
}

func TestForgejoCheckModeFailsWithoutTools(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found on PATH: the Forgejo hook tests need sh")
	}
	// A PATH holding only sh: git, curl and jq are missing.
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	script := embeddedScriptFile(t, fjScript)
	cmd := exec.Command(sh, script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + bin, "FORGEJO_TOKEN=test-token", "MILL_HOOK_CHECK=1", "TMPDIR=" + t.TempDir()}
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("check passed without git, curl and jq: %s", out)
	}
	if !strings.Contains(string(out), "forgejo hook: git not found") {
		t.Fatalf("output = %q, want the missing tool named", out)
	}
}

func TestForgejoUnknownEventFailsClearly(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		name, docEvent string
		env            []string
		want           string
	}{
		{"from the document", "bogus", nil, `unknown event "bogus"`},
		{"from the environment", "publish", []string{"MILL_HOOK_EVENT=other"}, `unknown event "other"`},
		{"none", "", nil, "no event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			stdin := fjInput(t, map[string]any{"event": tc.docEvent})
			res := fjRunHook(t, t.TempDir(), stdin, append(fjEnv(s), tc.env...)...)
			if res.Code != 1 || !strings.HasPrefix(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, tc.want) {
				t.Fatalf("exit %d, stderr %q; want 1 and %q", res.Code, res.Stderr, tc.want)
			}
			if reqs := s.recorded(); len(reqs) != 0 {
				t.Fatalf("requests = %+v for an unknown event, want none", reqs)
			}
		})
	}
}
