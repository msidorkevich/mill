package hooks_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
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
	Query  string
	Auth   string
	Body   string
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
	// fjUserStatus, when set, answers GET /user with this error status.
	fjUserStatus int
	// createStatus and patchStatus, when set, answer POST /pulls and PATCH /pulls/{index} with
	// this error status.
	createStatus, patchStatus int
	// statusRefusal, when set, answers POST /statuses/{sha} with this error status.
	statusRefusal int
	// statusReadRefusal, when set, answers GET /commits/{sha}/status with this error status.
	statusReadRefusal int
	// combined is the combined commit status of every commit, as Forgejo answers it; its
	// statuses are served fjPageSize per page.
	combined map[string]any
	// pulls are the repository's pull requests, newest first as Forgejo lists them.
	pulls    []map[string]any
	requests []fjRequest
	// runs are the Actions runs the fake serves; nil means the server has no Actions API.
	runs []map[string]any
	// runsStatus and rerunStatus, when set, answer the runs list and the rerun with this error.
	runsStatus, rerunStatus int
	// fjcUser is the account GET /user answers; fjcIssue, fjcReviews (by PR number) and
	// fjcReviewComments (by review id) are the pr-comments data, served fjPageSize per page.
	fjcUser           string
	fjcIssue          map[int][]map[string]any
	fjcReviews        map[int][]map[string]any
	fjcReviewComments map[string][]map[string]any
}

// fjPageSize is the fake's maximum page size: lower than the hook's limit=50, so a list of a few
// pull requests already spans pages.
const fjPageSize = 2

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
	reqBody, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("read request body: %v", err)
	}
	s.requests = append(s.requests, fjRequest{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery,
		Auth: r.Header.Get("Authorization"), Body: string(reqBody)})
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
	pullsPath := repoPath + "/pulls"
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user" && s.fjUserStatus != 0:
		answer(s.fjUserStatus, map[string]any{"message": "token does not have at least one of required scope(s): [read:user]"})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/user":
		answer(http.StatusOK, map[string]any{"login": s.fjcUser})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/issues/") && strings.HasSuffix(r.URL.Path, "/comments"):
		n, _ := strconv.Atoi(strings.Split(strings.TrimPrefix(r.URL.Path, repoPath+"/issues/"), "/")[0])
		answer(http.StatusOK, fjcPage(r, s.fjcIssue[n]))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/") && strings.HasSuffix(r.URL.Path, "/reviews"):
		n, _ := strconv.Atoi(strings.Split(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "/")[0])
		answer(http.StatusOK, fjcPage(r, s.fjcReviews[n]))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/") && strings.HasSuffix(r.URL.Path, "/comments") && strings.Contains(r.URL.Path, "/reviews/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "/")
		answer(http.StatusOK, fjcPage(r, s.fjcReviewComments[parts[2]]))
	case r.Method == http.MethodGet && r.URL.Path == pullsPath:
		state := r.URL.Query().Get("state")
		var list []map[string]any
		for _, pr := range s.pulls {
			if state == "all" || pr["state"] == state {
				list = append(list, pr)
			}
		}
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 {
			page = 1
		}
		size := fjPageSize
		if limit, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && limit > 0 && limit < size {
			size = limit
		}
		lo, hi := min((page-1)*size, len(list)), min(page*size, len(list))
		answer(http.StatusOK, append([]map[string]any{}, list[lo:hi]...))
	case r.Method == http.MethodPost && r.URL.Path == pullsPath:
		if s.createStatus != 0 {
			answer(s.createStatus, map[string]any{"message": "pull request already exists for these targets"})
			return
		}
		var in struct{ Head, Base, Title, Body string }
		if err := json.Unmarshal(reqBody, &in); err != nil {
			answer(http.StatusUnprocessableEntity, map[string]any{"message": "bad JSON: " + err.Error()})
			return
		}
		number := 1
		for _, pr := range s.pulls {
			if n := int(pr["number"].(float64)); n >= number {
				number = n + 1
			}
		}
		pr := map[string]any{
			"number": float64(number), "state": "open", "title": in.Title, "body": in.Body,
			"html_url": fmt.Sprintf("https://forge.example/%s/%s/pulls/%d", s.owner, s.repo, number),
			"head":     map[string]any{"ref": in.Head}, "base": map[string]any{"ref": in.Base},
			"merged": false, "merged_at": nil,
		}
		s.pulls = append([]map[string]any{pr}, s.pulls...)
		answer(http.StatusCreated, pr)
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, pullsPath+"/"):
		if s.patchStatus != 0 {
			answer(s.patchStatus, map[string]any{"message": "user should have permission to edit the pull request"})
			return
		}
		var in map[string]string
		if err := json.Unmarshal(reqBody, &in); err != nil {
			answer(http.StatusUnprocessableEntity, map[string]any{"message": "bad JSON: " + err.Error()})
			return
		}
		for _, pr := range s.pulls {
			if fmt.Sprint(pr["number"]) != strings.TrimPrefix(r.URL.Path, pullsPath+"/") {
				continue
			}
			for k, v := range in {
				if k == "base" {
					pr["base"] = map[string]any{"ref": v}
				} else {
					pr[k] = v
				}
			}
			answer(http.StatusCreated, pr)
			return
		}
		answer(http.StatusNotFound, map[string]any{"message": "pull request does not exist"})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, repoPath+"/statuses/"):
		if s.statusRefusal != 0 {
			answer(s.statusRefusal, map[string]any{"message": "user should have permission to write the commit status"})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/0000000000000000000000000000000000000000") {
			answer(http.StatusUnprocessableEntity, map[string]any{"message": "no such commit"})
			return
		}
		answer(http.StatusCreated, map[string]any{"id": 1})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/commits/") && strings.HasSuffix(r.URL.Path, "/status"):
		if s.statusReadRefusal != 0 {
			answer(s.statusReadRefusal, map[string]any{"message": "token does not have at least one of required scope(s): [read:repository]"})
			return
		}
		if s.combined == nil {
			answer(http.StatusOK, map[string]any{"state": "", "total_count": 0, "statuses": nil})
			return
		}
		statuses, _ := s.combined["statuses"].([]any)
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil || page < 1 {
			page = 1
		}
		lo, hi := min((page-1)*fjPageSize, len(statuses)), min(page*fjPageSize, len(statuses))
		out := map[string]any{}
		for k, v := range s.combined {
			out[k] = v
		}
		out["statuses"] = append([]any{}, statuses[lo:hi]...)
		answer(http.StatusOK, out)
	case r.Method == http.MethodGet && r.URL.Path == repoPath:
		if s.repoStatus != 0 {
			answer(s.repoStatus, map[string]any{"message": "The target couldn't be found."})
			return
		}
		answer(http.StatusOK, map[string]any{"full_name": s.owner + "/" + s.repo, "default_branch": "main"})
	case r.Method == http.MethodGet && r.URL.Path == repoPath+"/actions/runs" && s.runs != nil:
		if s.runsStatus != 0 {
			answer(s.runsStatus, map[string]any{"message": "runs refused"})
			return
		}
		var list []map[string]any
		for _, run := range s.runs {
			if run["head_sha"] == r.URL.Query().Get("head_sha") {
				list = append(list, run)
			}
		}
		answer(http.StatusOK, map[string]any{"workflow_runs": list, "total_count": len(list)})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, repoPath+"/actions/runs/") && strings.HasSuffix(r.URL.Path, "/rerun") && s.runs != nil:
		if s.rerunStatus != 0 {
			answer(s.rerunStatus, map[string]any{"message": "rerun refused"})
			return
		}
		w.WriteHeader(http.StatusNoContent)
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
			if got, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n"); got != tc.wantURL {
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
	if got, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n"); got != "https://forge.example/api/v1/repos/acme/widgets" {
		want := "https://forge.example/api/v1/repos/acme/widgets"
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
	if len(reqs) < 1 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/repos/acme/widgets" {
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
	if len(reqs) == 0 || reqs[0].Auth != "token "+token {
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
	if len(reqs) != 2 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/api/v1/repos/acme/widgets" ||
		reqs[1].Method != http.MethodGet || reqs[1].Path != "/api/v1/user" {
		t.Fatalf("requests = %+v, want GET /api/v1/repos/acme/widgets then GET /api/v1/user", reqs)
	}
}

func TestForgejoCheckModeFailsNamingReadUserWhenUserIsRefused(t *testing.T) {
	fjRequireTools(t)
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.fjUserStatus = code })
			dir := fjGitRepo(t, "https://forge.example/acme/widgets.git")
			res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1")...)
			if res.Code != 1 {
				t.Fatalf("exit %d with GET /user refused, want 1\nstdout: %s", res.Code, res.Stdout)
			}
			for _, want := range []string{"forgejo hook: ", "read:user", "pr-comments", fmt.Sprintf("HTTP %d", code), "required scope"} {
				if !strings.Contains(res.Stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
				}
			}
		})
	}
}

func TestForgejoCheckModeFailsNamingTheStatusWhenUserAnswersAnotherError(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLocked(func() { s.fjUserStatus = http.StatusInternalServerError })
	dir := fjGitRepo(t, "https://forge.example/acme/widgets.git")
	res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code != 1 {
		t.Fatalf("exit %d with GET /user failing, want 1\nstdout: %s", res.Code, res.Stdout)
	}
	for _, want := range []string{"HTTP 500", "MILL_FORGEJO_API"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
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

// fjLoadPulls gives the server the recorded pull requests of testdata/forgejo/<dir>/pulls.json.
func (s *fjServer) fjLoadPulls(dir string) {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "forgejo", dir, "pulls.json"))
	if err != nil {
		s.t.Fatal(err)
	}
	var pulls []map[string]any
	if err := json.Unmarshal(data, &pulls); err != nil {
		s.t.Fatalf("testdata/forgejo/%s/pulls.json: %v", dir, err)
	}
	s.fjLocked(func() { s.pulls = pulls })
}

// fjWrites returns the POST and PATCH requests the server received.
func (s *fjServer) fjWrites() []fjRequest {
	var writes []fjRequest
	for _, r := range s.recorded() {
		if r.Method != http.MethodGet {
			writes = append(writes, r)
		}
	}
	return writes
}

// fjPayload decodes the JSON body of a request.
func fjPayload(t *testing.T, r fjRequest) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(r.Body), &v); err != nil {
		t.Fatalf("%s %s body %q: %v", r.Method, r.Path, r.Body, err)
	}
	return v
}

// fjExpectOK fails the test unless the run exited 0.
func fjExpectOK(t *testing.T, res fjResult) {
	t.Helper()
	if res.Code != 0 {
		t.Fatalf("exit %d, stdout %q, stderr %q; want 0", res.Code, res.Stdout, res.Stderr)
	}
}

// fjExpectOneWrite fails the test unless the server received exactly one write, method path,
// and returns its payload.
func fjExpectOneWrite(t *testing.T, s *fjServer, method, path string) map[string]any {
	t.Helper()
	writes := s.fjWrites()
	if len(writes) != 1 || writes[0].Method != method || writes[0].Path != path {
		t.Fatalf("writes = %+v, want one %s %s", writes, method, path)
	}
	return fjPayload(t, writes[0])
}

const fjPullsPath = "/api/v1/repos/acme/widgets/pulls"

func TestForgejoPublishCreatesDraftWithWIPPrefixAndPrintsURL(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("open-ready") // open PRs of other branches only, over two pages
	s.fjLocked(func() { s.pulls = s.pulls[:2] })
	res := fjRunHook(t, t.TempDir(), fjInput(t, nil), fjEnv(s)...)
	fjExpectOK(t, res)
	got := fjExpectOneWrite(t, s, http.MethodPost, fjPullsPath)
	want := map[string]any{"head": "mill/g1/feature", "base": "main", "title": "WIP: Add the feature", "body": "Implements the feature."}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("POST payload = %v, want %v", got, want)
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/10\n" {
		t.Fatalf("stdout = %q, want the new PR's html_url", res.Stdout)
	}
}

func TestForgejoDraftOffCreatesWithoutWIPPrefix(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	res := fjRunHook(t, t.TempDir(), fjInput(t, nil), append(fjEnv(s), "MILL_FORGEJO_DRAFT=0")...)
	fjExpectOK(t, res)
	got := fjExpectOneWrite(t, s, http.MethodPost, fjPullsPath)
	if got["title"] != "Add the feature" {
		t.Fatalf("title = %q with MILL_FORGEJO_DRAFT=0, want no WIP prefix", got["title"])
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/1\n" {
		t.Fatalf("stdout = %q, want the new PR's html_url", res.Stdout)
	}
}

func TestForgejoUpdateAfterPublishPatchesWithoutDuplicate(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	fjExpectOK(t, fjRunHook(t, t.TempDir(), fjInput(t, nil), fjEnv(s)...))
	s.fjLocked(func() { s.requests = nil })
	stdin := fjInput(t, map[string]any{"event": "update", "title": "Add the better feature", "description": "Now better."})
	res := fjRunHook(t, t.TempDir(), stdin, fjEnv(s)...)
	fjExpectOK(t, res)
	got := fjExpectOneWrite(t, s, http.MethodPatch, fjPullsPath+"/1")
	want := map[string]any{"title": "WIP: Add the better feature", "body": "Now better."}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("PATCH payload = %v, want %v (no base: it did not change)", got, want)
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/1\n" {
		t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
	}
	var n int
	s.fjLocked(func() { n = len(s.pulls) })
	if n != 1 {
		t.Fatalf("%d pull requests after publish and update, want 1", n)
	}
}

func TestForgejoUpdateKeepsWIPPrefixOnlyWhileDraft(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct{ fixture, wantTitle string }{
		{"open-draft", "WIP: Add the feature"},
		{"open-ready", "Add the feature"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLoadPulls(tc.fixture) // the branch's PR #7 is on the second page
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update"}), fjEnv(s)...)
			fjExpectOK(t, res)
			got := fjExpectOneWrite(t, s, http.MethodPatch, fjPullsPath+"/7")
			if got["title"] != tc.wantTitle || got["body"] != "Implements the feature." {
				t.Fatalf("PATCH payload = %v, want title %q and the description", got, tc.wantTitle)
			}
			if _, ok := got["base"]; ok {
				t.Fatalf("PATCH payload = %v carries base, want none: the base did not change", got)
			}
			if res.Stdout != "https://forge.example/acme/widgets/pulls/7\n" {
				t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
			}
		})
	}
}

func TestForgejoStackedPRIsRetargetedWithPatchBase(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("stacked") // PR #7 of the branch targets mill/g1/parent
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update", "base_branch": "main"}), fjEnv(s)...)
	fjExpectOK(t, res)
	got := fjExpectOneWrite(t, s, http.MethodPatch, fjPullsPath+"/7")
	if got["base"] != "main" || got["title"] != "WIP: Add the feature" {
		t.Fatalf("PATCH payload = %v, want base main and the draft title", got)
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/7\n" {
		t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
	}
}

func TestForgejoStackedDescriptionNamesParentPR(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		name, fixture, wantBody string
	}{
		{"parent open", "stacked", "Stacked on #5: merge that first\n\nImplements the feature."},
		{"parent without PR", "", "Stacked on mill/g1/parent\n\nImplements the feature."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			if tc.fixture != "" {
				s.fjLoadPulls(tc.fixture)
			}
			stdin := fjInput(t, map[string]any{"base_branch": "mill/g1/parent", "parent_review_branch": "mill/g1/parent"})
			fjExpectOK(t, fjRunHook(t, t.TempDir(), stdin, fjEnv(s)...))
			writes := s.fjWrites()
			if len(writes) != 1 {
				t.Fatalf("writes = %+v, want one", writes)
			}
			got := fjPayload(t, writes[0])
			if got["body"] != tc.wantBody {
				t.Fatalf("body = %q, want %q", got["body"], tc.wantBody)
			}
			if _, ok := got["base"]; ok && writes[0].Method == http.MethodPatch {
				t.Fatalf("PATCH payload = %v carries base, want none: the base did not change", got)
			}
		})
	}
}

func TestForgejoUpdateOpensNoPRWhenNewestWasMerged(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("merged") // the branch's newest PR #4 was merged into main
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update"}), fjEnv(s)...)
	fjExpectOK(t, res)
	if writes := s.fjWrites(); len(writes) != 0 {
		t.Fatalf("writes = %+v, want none: the PR was merged", writes)
	}
	if !strings.Contains(res.Stdout, "pull request #4 of mill/g1/feature was already merged into main") {
		t.Fatalf("stdout = %q, want the merged PR named", res.Stdout)
	}
}

func TestForgejoUpdateOpensPRWhenNewestWasClosedUnmerged(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("merged-then-closed") // #3 merged, the newer #4 closed unmerged
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update"}), fjEnv(s)...)
	fjExpectOK(t, res)
	fjExpectOneWrite(t, s, http.MethodPost, fjPullsPath)
	if res.Stdout != "https://forge.example/acme/widgets/pulls/10\n" {
		t.Fatalf("stdout = %q, want the new PR's html_url", res.Stdout)
	}
}

func TestForgejoPublishFailsOnHTTPErrorOfCreateOrUpdate(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		name, fixture string
		set           func(s *fjServer)
		want          []string
	}{
		{"create", "", func(s *fjServer) { s.createStatus = http.StatusConflict },
			[]string{"POST ", "HTTP 409", "pull request already exists"}},
		{"update", "open-draft", func(s *fjServer) { s.patchStatus = http.StatusForbidden },
			[]string{"PATCH ", "/pulls/7", "HTTP 403", "permission to edit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			if tc.fixture != "" {
				s.fjLoadPulls(tc.fixture)
			}
			s.fjLocked(func() { tc.set(s) })
			res := fjRunHook(t, t.TempDir(), fjInput(t, nil), fjEnv(s)...)
			if res.Code == 0 || !strings.HasPrefix(res.Stderr, "forgejo hook: ") {
				t.Fatalf("exit %d, stderr %q; want non-zero and a forgejo hook message", res.Code, res.Stderr)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.Stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
				}
			}
			if res.Stdout != "" {
				t.Errorf("stdout = %q, want no URL on failure", res.Stdout)
			}
		})
	}
}

const fjStatusPath = "/api/v1/repos/acme/widgets/statuses/0123456789abcdef0123456789abcdef01234567"

// fjMergeFirst is a merge_first list with one dependency, landed or not.
func fjMergeFirst(landed bool) []map[string]any {
	return []map[string]any{{"task_id": "g1/parent", "review_branch": "mill/g1/parent", "pr_number": 7, "landed": landed}}
}

// fjStatusWrites returns the payloads of the commit status writes the server received.
func fjStatusWrites(t *testing.T, s *fjServer) []map[string]any {
	t.Helper()
	var got []map[string]any
	for _, w := range s.fjWrites() {
		if strings.Contains(w.Path, "/statuses/") {
			if w.Path != fjStatusPath {
				t.Errorf("status written to %s, want %s", w.Path, fjStatusPath)
			}
			got = append(got, fjPayload(t, w))
		}
	}
	return got
}

func TestForgejoMergeOrderIsPendingThenSuccessOnceParentLanded(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("stacked") // PR #7 of the branch targets mill/g1/parent
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update", "base_branch": "mill/g1/parent",
		"parent_review_branch": "mill/g1/parent", "merge_first": fjMergeFirst(false)}), fjEnv(s)...)
	fjExpectOK(t, res)
	got := fjStatusWrites(t, s)
	if len(got) != 1 || got[0]["state"] != "pending" || got[0]["context"] != "mill/merge-order" || got[0]["description"] != "waits for #7" {
		t.Fatalf("status writes = %v, want one pending mill/merge-order waiting for #7", got)
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/7\n" {
		t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
	}

	s.fjLocked(func() { s.requests = nil })
	res = fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "update", "base_branch": "main",
		"parent_review_branch": "mill/g1/parent", "merge_first": fjMergeFirst(true)}), fjEnv(s)...)
	fjExpectOK(t, res)
	got = fjStatusWrites(t, s)
	if len(got) != 1 || got[0]["state"] != "success" || got[0]["context"] != "mill/merge-order" || got[0]["description"] != "targets the base branch" {
		t.Fatalf("status writes = %v, want one success mill/merge-order", got)
	}
}

func TestForgejoMergeOrderPostsNoStatusWithoutMergeFirst(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	fjExpectOK(t, fjRunHook(t, t.TempDir(), fjInput(t, nil), fjEnv(s)...))
	if got := fjStatusWrites(t, s); len(got) != 0 {
		t.Fatalf("status writes = %v, want none", got)
	}
}

const fjHeadSHA = "0123456789abcdef0123456789abcdef01234567"

// fjWithRuns gives the fake an Actions API with a run of the head commit and one of another.
func fjWithRuns(s *fjServer) {
	s.fjLocked(func() {
		s.runs = []map[string]any{
			{"id": 7, "head_sha": fjHeadSHA},
			{"id": 8, "head_sha": "ffffffffffffffffffffffffffffffffffffffff"},
		}
	})
}

func TestForgejoRerunRerunsTheRunsOfTheHeadCommit(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	fjWithRuns(s)
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "rerun"}), fjEnv(s)...)
	fjExpectOK(t, res)
	writes := s.fjWrites()
	if len(writes) != 1 || writes[0].Method != "POST" || writes[0].Path != "/api/v1/repos/acme/widgets/actions/runs/7/rerun" {
		t.Fatalf("writes = %+v, want one POST .../actions/runs/7/rerun", writes)
	}
}

func TestForgejoRerunTakesTheEventFromTheEnvironment(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	fjWithRuns(s)
	env := append(fjEnv(s), "MILL_HOOK_EVENT=rerun")
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "publish"}), env...)
	fjExpectOK(t, res)
	if writes := s.fjWrites(); len(writes) != 1 || !strings.HasSuffix(writes[0].Path, "/actions/runs/7/rerun") {
		t.Fatalf("writes = %+v, want one rerun of run 7", writes)
	}
}

func TestForgejoRerunFailsWhenServerHasNoRerunEndpoint(t *testing.T) {
	fjRequireTools(t)
	const want = "forgejo hook: re-running CI is not supported by this server"
	t.Run("no actions api", func(t *testing.T) {
		s := fjNewServer(t, "acme", "widgets")
		res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "rerun"}), fjEnv(s)...)
		if res.Code == 0 || strings.TrimSpace(res.Stderr) != want {
			t.Fatalf("exit %d, stderr %q, want failure with exactly %q", res.Code, res.Stderr, want)
		}
	})
	for _, code := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		t.Run(fmt.Sprint("rerun ", code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			fjWithRuns(s)
			s.fjLocked(func() { s.rerunStatus = code })
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "rerun"}), fjEnv(s)...)
			if res.Code == 0 || strings.TrimSpace(res.Stderr) != want {
				t.Fatalf("exit %d, stderr %q, want failure with exactly %q", res.Code, res.Stderr, want)
			}
		})
	}
}

func TestForgejoRerunFailsOnAPIErrorWithStatus(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct{ name, field string }{{"list", "runs"}, {"rerun", "rerun"}} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			fjWithRuns(s)
			s.fjLocked(func() {
				if tc.field == "runs" {
					s.runsStatus = http.StatusForbidden
				} else {
					s.rerunStatus = http.StatusForbidden
				}
			})
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "rerun"}), fjEnv(s)...)
			if res.Code == 0 || !strings.Contains(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, "HTTP 403") || strings.Contains(res.Stderr, "not supported") {
				t.Fatalf("exit %d, stderr %q, want failure naming HTTP 403", res.Code, res.Stderr)
			}
		})
	}
}

// fjPR is a pull request as the fake Forgejo lists it; a merged one is closed with merged set.
func fjPR(number int, state string, merged bool, head, base string) map[string]any {
	url := fmt.Sprintf("https://forge.example/acme/widgets/pulls/%d", number)
	pr := map[string]any{
		"number": number, "state": state, "merged": merged, "merged_at": nil,
		"title": fmt.Sprintf("PR %d", number), "html_url": url,
		"head": map[string]any{"ref": head}, "base": map[string]any{"ref": base},
	}
	if merged {
		pr["merged_at"] = "2026-12-20T10:00:00Z"
	}
	return pr
}

// fjPRLabeled is fjPR for a PR whose head.label names the branch and whose head.ref is not the branch,
// as Forgejo answers once the branch is deleted.
func fjPRLabeled(number int, state string, merged bool, label, ref, base string) map[string]any {
	pr := fjPR(number, state, merged, ref, base)
	pr["head"] = map[string]any{"ref": ref, "label": label}
	return pr
}

func TestForgejoPRStateMatchesHeadLabelWhenRefIsRewritten(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLocked(func() {
		s.pulls = []map[string]any{fjPRLabeled(7, "closed", true, "mill/g1/a", "refs/pull/7/head", "main")}
	})
	in := fjInput(t, map[string]any{"event": "pr-state", "branch": "mill/g1/a"})
	res := fjRunHook(t, t.TempDir(), in, fjEnv(s)...)
	fjExpectOK(t, res)
	var got prStateDoc
	decodeOne(t, res.Stdout, &got)
	want := prStateDoc{"mill/pr-state@1", 7, "merged", "main", "https://forge.example/acme/widgets/pulls/7"}
	if got != want {
		t.Fatalf("pr-state = %+v, want %+v", got, want)
	}
}

func TestForgejoPRStateReportsEachState(t *testing.T) {
	fjRequireTools(t)
	cases := []struct {
		name string
		prs  []map[string]any
		want prStateDoc
	}{
		{"merged", []map[string]any{fjPR(7, "closed", true, "mill/g1/a", "main")},
			prStateDoc{"mill/pr-state@1", 7, "merged", "main", "https://forge.example/acme/widgets/pulls/7"}},
		{"closed", []map[string]any{fjPR(8, "closed", false, "mill/g1/a", "release")},
			prStateDoc{"mill/pr-state@1", 8, "closed", "release", "https://forge.example/acme/widgets/pulls/8"}},
		{"open", []map[string]any{fjPR(9, "open", false, "mill/g1/a", "progress/g1")},
			prStateDoc{"mill/pr-state@1", 9, "open", "progress/g1", "https://forge.example/acme/widgets/pulls/9"}},
		{"none", []map[string]any{fjPR(10, "open", false, "mill/g1/other", "main")},
			prStateDoc{"mill/pr-state@1", 0, "none", "", ""}},
		{"newest wins across pages", []map[string]any{
			fjPR(3, "closed", false, "mill/g1/a", "main"), fjPR(4, "open", false, "mill/g1/b", "main"),
			fjPR(5, "open", false, "mill/g1/c", "main"), fjPR(12, "open", false, "mill/g1/a", "main")},
			prStateDoc{"mill/pr-state@1", 12, "open", "main", "https://forge.example/acme/widgets/pulls/12"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.pulls = c.prs })
			in := fjInput(t, map[string]any{"event": "pr-state", "branch": "mill/g1/a"})
			res := fjRunHook(t, t.TempDir(), in, fjEnv(s)...)
			fjExpectOK(t, res)
			var got prStateDoc
			decodeOne(t, res.Stdout, &got)
			if got != c.want {
				t.Fatalf("pr-state = %+v, want %+v", got, c.want)
			}
			if writes := s.fjWrites(); len(writes) != 0 {
				t.Fatalf("writes = %+v for a query, want none", writes)
			}
		})
	}
}

func TestForgejoPRListKeepsOpenPRsMatchingPatternAcrossPages(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLocked(func() {
		s.pulls = []map[string]any{
			fjPR(1, "open", false, "progress/g66", "main"),
			fjPR(2, "open", false, "review/g1/a", "main"),
			fjPR(3, "closed", true, "progress/g65", "main"),
			fjPR(4, "open", false, "other/progress/g1", "main"),
			fjPR(5, "open", false, "progress/g67", "release"),
		}
	})
	in := fjInput(t, map[string]any{"event": "pr-list", "branch_pattern": "progress/*"})
	res := fjRunHook(t, t.TempDir(), in, fjEnv(s)...)
	fjExpectOK(t, res)
	var got prListDoc
	decodeOne(t, res.Stdout, &got)
	if got.Schema != "mill/pr-list@1" || len(got.PRs) != 2 {
		t.Fatalf("pr-list = %+v, want mill/pr-list@1 with #1 and #5", got)
	}
	if p := got.PRs[0]; p.Number != 1 || p.Branch != "progress/g66" || p.Target != "main" ||
		p.URL != "https://forge.example/acme/widgets/pulls/1" || p.Title != "PR 1" {
		t.Fatalf("prs[0] = %+v, want #1 from progress/g66 to main", p)
	}
	if p := got.PRs[1]; p.Number != 5 || p.Branch != "progress/g67" || p.Target != "release" {
		t.Fatalf("prs[1] = %+v, want #5 from progress/g67 to release", p)
	}
}

func TestForgejoPRListPrintsEmptyListWhenNothingMatches(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLocked(func() { s.pulls = []map[string]any{fjPR(1, "open", false, "review/g1/a", "main")} })
	in := fjInput(t, map[string]any{"event": "pr-list", "branch_pattern": "progress/*"})
	res := fjRunHook(t, t.TempDir(), in, fjEnv(s)...)
	fjExpectOK(t, res)
	var got prListDoc
	decodeOne(t, res.Stdout, &got)
	if got.Schema != "mill/pr-list@1" || len(got.PRs) != 0 || !strings.Contains(res.Stdout, `"prs": []`) {
		t.Fatalf("stdout = %q, want an empty mill/pr-list@1", res.Stdout)
	}
}

func TestForgejoPRQueriesFailOnHTTPError(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		name  string
		extra map[string]any
	}{
		{"pr-state", map[string]any{"event": "pr-state", "branch": "mill/g1/a"}},
		{"pr-list", map[string]any{"event": "pr-list", "branch_pattern": "progress/*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.wantAuth = "token other" }) // every request is answered 401
			res := fjRunHook(t, t.TempDir(), fjInput(t, tc.extra), fjEnv(s)...)
			if res.Code == 0 || res.Stdout != "" || !strings.HasPrefix(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, "HTTP 401") {
				t.Fatalf("exit %d, stdout %q, stderr %q; want non-zero, no output and a forgejo hook HTTP 401 message", res.Code, res.Stdout, res.Stderr)
			}
		})
	}
}

// fjcPage returns the page of list the limit and page query parameters select, at most
// fjPageSize items long.
func fjcPage(r *http.Request, list []map[string]any) []map[string]any {
	page, err := strconv.Atoi(r.URL.Query().Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	lo, hi := min((page-1)*fjPageSize, len(list)), min(page*fjPageSize, len(list))
	return append([]map[string]any{}, list[lo:hi]...)
}

// fjcFixtureServer is a fake Forgejo API where alice is authenticated and PR 42 (from branch
// mill/g1/a) holds the recorded comments of testdata/forgejo/pr-comments.
func fjcFixtureServer(t *testing.T) *fjServer {
	t.Helper()
	s := fjNewServer(t, "acme", "widgets")
	var user struct {
		Login string `json:"login"`
	}
	var issue, reviews []map[string]any
	var reviewComments map[string][]map[string]any
	embeddedFixture(t, "forgejo", "user.json", &user)
	embeddedFixture(t, "forgejo", "issue.json", &issue)
	embeddedFixture(t, "forgejo", "reviews.json", &reviews)
	embeddedFixture(t, "forgejo", "review-comments.json", &reviewComments)
	s.fjLocked(func() {
		s.fjcUser = user.Login
		s.fjcIssue = map[int][]map[string]any{42: issue}
		s.fjcReviews = map[int][]map[string]any{42: reviews}
		s.fjcReviewComments = reviewComments
		s.pulls = []map[string]any{fjPR(42, "open", false, "mill/g1/a", "main")}
	})
	return s
}

// fjcComment is one comment of the mill/pr-comments@1 document.
type fjcComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Body      string `json:"body"`
	Confirmed bool   `json:"confirmed"`
}

// fjcDoc is the mill/pr-comments@1 document.
type fjcDoc struct {
	Schema   string        `json:"schema"`
	Comments *[]fjcComment `json:"comments"`
}

// fjcRun runs a pr-comments query with extra fields and decodes the answer.
func fjcRun(t *testing.T, s *fjServer, extra map[string]any) fjcDoc {
	t.Helper()
	extra["event"] = "pr-comments"
	res := fjRunHook(t, t.TempDir(), fjInput(t, extra), fjEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc fjcDoc
	decodeOne(t, res.Stdout, &doc)
	if doc.Schema != "mill/pr-comments@1" || doc.Comments == nil {
		t.Fatalf("answer = %s, want a mill/pr-comments@1 with comments", res.Stdout)
	}
	return doc
}

func fjcByID(comments []fjcComment) map[string]fjcComment {
	out := map[string]fjcComment{}
	for _, c := range comments {
		out[c.ID] = c
	}
	return out
}

func TestForgejoPRCommentsMatchesRecordedFixtures(t *testing.T) {
	fjRequireTools(t)
	s := fjcFixtureServer(t)
	got := fjcRun(t, s, map[string]any{"pr": 42})
	var want fjcDoc
	embeddedFixture(t, "forgejo", "want.json", &want)
	if !slices.Equal(*got.Comments, *want.Comments) {
		t.Fatalf("comments:\n got  %+v\n want %+v", *got.Comments, *want.Comments)
	}
	for _, c := range *got.Comments {
		code := strings.HasPrefix(c.ID, "review-")
		if code != (c.Path != "") || code != (c.Line != 0) {
			t.Errorf("comment %s: path %q line %d, want path and line only on review comments", c.ID, c.Path, c.Line)
		}
	}
}

func TestForgejoPRCommentsFindsOpenPROfBranch(t *testing.T) {
	fjRequireTools(t)
	s := fjcFixtureServer(t)
	got := fjcRun(t, s, map[string]any{"branch": "mill/g1/a"})
	var want fjcDoc
	embeddedFixture(t, "forgejo", "want.json", &want)
	if !slices.Equal(*got.Comments, *want.Comments) {
		t.Fatalf("comments:\n got  %+v\n want %+v", *got.Comments, *want.Comments)
	}
}

func TestForgejoPRCommentsMillFixByMeConfirms(t *testing.T) {
	fjRequireTools(t)
	s := fjcFixtureServer(t)
	byID := fjcByID(*fjcRun(t, s, map[string]any{"pr": 42}).Comments)
	// issue-2001: linked URL; issue-2004: bare id; issue-2006: quote; review-1001: same thread.
	for _, id := range []string{"issue-2001", "issue-2004", "issue-2006", "review-1001"} {
		if c, ok := byID[id]; !ok || !c.Confirmed {
			t.Errorf("%s has a /mill fix by the authenticated user: want listed and confirmed, got %+v", id, c)
		}
	}
	// Marker-only /mill fix comments of mine are left out; an ordinary one is listed.
	for _, id := range []string{"issue-2003", "issue-2005", "issue-2007", "review-1004"} {
		if _, ok := byID[id]; ok {
			t.Errorf("%s is a /mill fix marker by the authenticated user: want it left out", id)
		}
	}
	for _, id := range []string{"issue-2002", "review-1002", "review-1003", "issue-2008"} {
		if byID[id].Confirmed {
			t.Errorf("%s has no /mill fix confirming it: want unconfirmed", id)
		}
	}
	if _, ok := byID["issue-2008"]; !ok {
		t.Errorf("issue-2008 is an ordinary comment of the authenticated user: want it listed")
	}
}

func TestForgejoPRCommentsMillFixBySomeoneElseDoesNotConfirm(t *testing.T) {
	fjRequireTools(t)
	s := fjcFixtureServer(t)
	s.fjLocked(func() {
		s.fjcUser = "dave"
	})
	byID := fjcByID(*fjcRun(t, s, map[string]any{"pr": 42}).Comments)
	for id, c := range byID {
		if c.Confirmed {
			t.Errorf("%s confirmed although the authenticated user wrote no /mill fix: %+v", id, c)
		}
	}
	if _, ok := byID["review-1004"]; !ok {
		t.Errorf("review-1004 is a /mill fix by someone else: want it listed")
	}
}

func TestForgejoPRCommentsBranchWithoutPRPrintsEmptyList(t *testing.T) {
	fjRequireTools(t)
	s := fjcFixtureServer(t)
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "pr-comments", "branch": "mill/g1/none"}), fjEnv(s)...)
	fjExpectOK(t, res)
	if got := strings.Join(strings.Fields(res.Stdout), ""); got != `{"schema":"mill/pr-comments@1","comments":[]}` {
		t.Fatalf("stdout = %q, want an empty mill/pr-comments@1", res.Stdout)
	}
}

func TestForgejoPRCommentsReadsEveryPage(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	var issue, reviews []map[string]any
	reviewComments := map[string][]map[string]any{}
	for i := 1; i <= 5; i++ {
		issue = append(issue, map[string]any{"id": 7000 + i, "user": map[string]any{"login": "carol"},
			"created_at": fmt.Sprintf("2026-12-01T11:00:%02dZ", i), "html_url": fmt.Sprintf("https://forge.example/i%d", i),
			"body": fmt.Sprintf("issue %d", i)})
	}
	for i := 1; i <= 5; i++ {
		reviews = append(reviews, map[string]any{"id": 800 + i, "user": map[string]any{"login": "bob"}})
		var list []map[string]any
		for j := 1; j <= 3; j++ {
			list = append(list, map[string]any{"id": 5000 + i*10 + j, "user": map[string]any{"login": "bob"},
				"created_at": fmt.Sprintf("2026-12-01T10:%02d:%02dZ", i, j), "html_url": fmt.Sprintf("https://forge.example/r%d%d", i, j),
				"path": "a.go", "position": i*10 + j, "body": fmt.Sprintf("review %d.%d", i, j)})
		}
		reviewComments[strconv.Itoa(800+i)] = list
	}
	// The /mill fix confirming issue 7005 (last item of the last page) is by alice.
	issue = append(issue, map[string]any{"id": 7006, "user": map[string]any{"login": "alice"},
		"created_at": "2026-12-01T11:01:00Z", "html_url": "https://forge.example/i6", "body": "/mill fix 7005"})
	s.fjLocked(func() {
		s.fjcUser = "alice"
		s.fjcIssue = map[int][]map[string]any{7: issue}
		s.fjcReviews = map[int][]map[string]any{7: reviews}
		s.fjcReviewComments = reviewComments
	})
	comments := *fjcRun(t, s, map[string]any{"pr": 7}).Comments
	if len(comments) != 20 {
		t.Fatalf("got %d comments, want all 20 (15 review + 5 conversation)", len(comments))
	}
	byID := fjcByID(comments)
	if c, ok := byID["review-5053"]; !ok || c.Path != "a.go" || c.Line != 53 {
		t.Errorf("review-5053 from the last pages: got %+v, want path a.go line 53", c)
	}
	if c, ok := byID["issue-7005"]; !ok || !c.Confirmed {
		t.Errorf("issue-7005 on the last page is confirmed by a later /mill fix: got %+v", c)
	}
}

func TestForgejoMergeOrderRefusedWriteOnlyWarns(t *testing.T) {
	fjRequireTools(t)
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.statusRefusal = code })
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"merge_first": fjMergeFirst(false)}), fjEnv(s)...)
			fjExpectOK(t, res)
			if !strings.Contains(res.Stderr, "forgejo hook: warning: ") || !strings.Contains(res.Stderr, fmt.Sprintf("HTTP %d", code)) {
				t.Errorf("stderr = %q, want a forgejo hook warning naming HTTP %d", res.Stderr, code)
			}
			if res.Stdout != "https://forge.example/acme/widgets/pulls/1\n" {
				t.Errorf("stdout = %q, want the new PR's html_url", res.Stdout)
			}
		})
	}
}

func TestForgejoMergeOrderCheckModeWarnsWhenTokenCannotWriteStatuses(t *testing.T) {
	fjRequireTools(t)
	dir := fjGitRepo(t, "https://forge.example/acme/widgets.git")
	for _, tc := range []struct {
		name    string
		refusal int
		want    string
	}{
		{"refused", http.StatusForbidden, "cannot write commit statuses"},
		{"allowed", 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.statusRefusal = tc.refusal })
			res := fjRunHook(t, dir, "", append(fjEnv(s), "MILL_HOOK_CHECK=1", "MILL_HOOK_EVENT=status")...)
			fjExpectCheckOK(t, res)
			if tc.want == "" {
				if res.Stderr != "" {
					t.Errorf("stderr = %q, want no warning", res.Stderr)
				}
				return
			}
			if !strings.Contains(res.Stderr, "forgejo hook: warning: ") || !strings.Contains(res.Stderr, tc.want) {
				t.Errorf("stderr = %q, want a warning containing %q", res.Stderr, tc.want)
			}
		})
	}
}

// fjLoadStatus gives the server the recorded combined status of testdata/forgejo/<dir>/status.json,
// and its pull requests when the directory records them.
func (s *fjServer) fjLoadStatus(dir string) {
	s.t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "forgejo", dir, "status.json"))
	if err != nil {
		s.t.Fatal(err)
	}
	var combined map[string]any
	if err := json.Unmarshal(data, &combined); err != nil {
		s.t.Fatalf("testdata/forgejo/%s/status.json: %v", dir, err)
	}
	s.fjLocked(func() { s.combined = combined })
	if _, err := os.Stat(filepath.Join("testdata", "forgejo", dir, "pulls.json")); err == nil {
		s.fjLoadPulls(dir)
	}
}

// fjStatusDoc is a mill/status@1 document the hook printed.
type fjStatusDoc struct {
	Schema    string  `json:"schema"`
	State     string  `json:"state"`
	URL       *string `json:"url"`
	Draft     *bool   `json:"draft"`
	Mergeable *string `json:"mergeable"`
	Checks    []struct {
		Name    string  `json:"name"`
		State   string  `json:"state"`
		URL     string  `json:"url"`
		Summary string  `json:"summary"`
		Log     *string `json:"log"`
	} `json:"checks"`
}

// fjRunStatus runs the status event with the document's extra fields and decodes its output.
func fjRunStatus(t *testing.T, s *fjServer, extra map[string]any) (fjStatusDoc, fjResult) {
	t.Helper()
	in := map[string]any{"event": "status"}
	for k, v := range extra {
		in[k] = v
	}
	res := fjRunHook(t, t.TempDir(), fjInput(t, in), fjEnv(s)...)
	fjExpectOK(t, res)
	var doc fjStatusDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout %q is not a JSON document: %v", res.Stdout, err)
	}
	if doc.Schema != "mill/status@1" {
		t.Fatalf("schema = %q, want mill/status@1", doc.Schema)
	}
	return doc, res
}

// fjCheckStates renders the checks as name=state, in order.
func fjCheckStates(doc fjStatusDoc) string {
	var parts []string
	for _, c := range doc.Checks {
		parts = append(parts, c.Name+"="+c.State)
	}
	return strings.Join(parts, " ")
}

func TestForgejoStatusMapsCombinedStatusToState(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		dir, state, checks string
	}{
		{"status-success", "success", "ci / test (push)=success ci / lint (push)=success ci / build (push)=success"},
		{"status-failure", "failure", "ci / test (push)=failure ci / lint (push)=success ci / deploy (push)=failure"},
		{"status-pending", "pending", "ci / test (push)=pending ci / lint (push)=success"},
		{"status-none", "none", ""},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLoadStatus(tc.dir)
			doc, _ := fjRunStatus(t, s, nil)
			if doc.State != tc.state || fjCheckStates(doc) != tc.checks {
				t.Fatalf("state %q, checks %q; want %q, %q", doc.State, fjCheckStates(doc), tc.state, tc.checks)
			}
		})
	}
}

func TestForgejoStatusChecksCarryNameURLAndDescription(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadStatus("status-success")
	doc, _ := fjRunStatus(t, s, nil)
	if len(doc.Checks) != 3 {
		t.Fatalf("checks = %+v, want 3", doc.Checks)
	}
	c := doc.Checks[0]
	if c.Name != "ci / test (push)" || c.URL != "https://forge.example/acme/widgets/actions/runs/41/jobs/0" || c.Summary != "Successful in 2m10s" {
		t.Fatalf("check = %+v, want the context, target_url and description of the status", c)
	}
}

func TestForgejoStatusLeavesOutMillContexts(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadStatus("status-mill-only") // mill/merge-order pending, CI success
	doc, _ := fjRunStatus(t, s, nil)
	if doc.State != "success" || fjCheckStates(doc) != "ci / test (push)=success" {
		t.Fatalf("state %q, checks %q; want success with only the CI check", doc.State, fjCheckStates(doc))
	}

	s.fjLocked(func() {
		s.combined["statuses"] = s.combined["statuses"].([]any)[:1]
		s.combined["total_count"] = 1
	})
	doc, _ = fjRunStatus(t, s, nil)
	if doc.State != "none" || len(doc.Checks) != 0 {
		t.Fatalf("state %q, checks %q; want none for a head with only mill's statuses", doc.State, fjCheckStates(doc))
	}
}

func TestForgejoStatusReportsDraftAndMergeableOfOpenPR(t *testing.T) {
	fjRequireTools(t)
	for _, tc := range []struct {
		dir, url, mergeable string
		draft               bool
	}{
		{"status-draft", "https://forge.example/acme/widgets/pulls/12", "unknown", true},
		{"status-draft-unmergeable", "https://forge.example/acme/widgets/pulls/12", "unknown", true},
		{"status-mergeable", "https://forge.example/acme/widgets/pulls/13", "mergeable", false},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLoadStatus(tc.dir)
			doc, _ := fjRunStatus(t, s, nil)
			if doc.URL == nil || *doc.URL != tc.url || doc.Draft == nil || *doc.Draft != tc.draft ||
				doc.Mergeable == nil || *doc.Mergeable != tc.mergeable {
				t.Fatalf("url %v, draft %v, mergeable %v; want %s, %v, %s", doc.URL, doc.Draft, doc.Mergeable, tc.url, tc.draft, tc.mergeable)
			}
		})
	}

	t.Run("ready PR with mergeable false is conflicting", func(t *testing.T) {
		s := fjNewServer(t, "acme", "widgets")
		s.fjLoadStatus("status-mergeable")
		s.fjLocked(func() { s.pulls[0]["mergeable"] = false })
		doc, _ := fjRunStatus(t, s, nil)
		if doc.Draft == nil || *doc.Draft || doc.Mergeable == nil || *doc.Mergeable != "conflicting" {
			t.Fatalf("draft %v, mergeable %v; want false, conflicting", doc.Draft, doc.Mergeable)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		s := fjNewServer(t, "acme", "widgets")
		s.fjLoadStatus("status-mergeable")
		s.fjLocked(func() { delete(s.pulls[0], "mergeable") })
		doc, _ := fjRunStatus(t, s, nil)
		if doc.Mergeable == nil || *doc.Mergeable != "unknown" {
			t.Fatalf("mergeable %v, want unknown for a PR without the mergeable field", doc.Mergeable)
		}
	})
}

func TestForgejoStatusWithoutOpenPRLeavesOutDraftAndMergeable(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadStatus("status-success")
	doc, _ := fjRunStatus(t, s, nil)
	if doc.URL != nil || doc.Draft != nil || doc.Mergeable != nil {
		t.Fatalf("url %v, draft %v, mergeable %v; want none without an open PR", doc.URL, doc.Draft, doc.Mergeable)
	}
}

func TestForgejoStatusCIProbeSkipsPRLookup(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadStatus("status-draft") // the branch has an open PR, which a probe must not read
	doc, _ := fjRunStatus(t, s, map[string]any{"ci_probe": true})
	if doc.State != "success" || doc.URL == nil || *doc.URL != "" || doc.Draft != nil || doc.Mergeable != nil {
		t.Fatalf("state %q, url %v, draft %v, mergeable %v; want success, url \"\" and no PR fields", doc.State, doc.URL, doc.Draft, doc.Mergeable)
	}
	for _, r := range s.recorded() {
		if strings.HasPrefix(r.Path, fjPullsPath) {
			t.Fatalf("CI probe read %s %s, want no pull request lookup", r.Method, r.Path)
		}
	}
}

func TestForgejoStatusFailingCheckHasNoLogAndWarns(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadStatus("status-failure")
	doc, res := fjRunStatus(t, s, nil)
	for _, c := range doc.Checks {
		if c.Log != nil {
			t.Errorf("check %s has log %q, want none", c.Name, *c.Log)
		}
	}
	for _, name := range []string{"ci / test (push)", "ci / deploy (push)"} {
		if !strings.Contains(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, name) {
			t.Errorf("stderr = %q, want a forgejo hook warning naming %s", res.Stderr, name)
		}
	}
	if strings.Contains(res.Stderr, "ci / lint (push)") {
		t.Errorf("stderr = %q warns about the passing check ci / lint (push)", res.Stderr)
	}
}

func TestForgejoStatusRefusedStatusesReadFails(t *testing.T) {
	fjRequireTools(t)
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLoadStatus("status-success")
			s.fjLocked(func() { s.statusReadRefusal = code })
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "status"}), fjEnv(s)...)
			if res.Code == 0 || strings.Contains(res.Stdout, "success") {
				t.Fatalf("exit %d, stdout %q; want non-zero and no success document", res.Code, res.Stdout)
			}
			if !strings.HasPrefix(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, fmt.Sprintf("HTTP %d", code)) {
				t.Fatalf("stderr = %q, want a forgejo hook error naming HTTP %d", res.Stderr, code)
			}
		})
	}
}

func TestForgejoReadyRemovesWIPPrefixOfDraft(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	fjExpectOK(t, fjRunHook(t, t.TempDir(), fjInput(t, nil), fjEnv(s)...)) // the draft: WIP: Add the feature
	s.fjLocked(func() { s.requests = nil })
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "ready"}), fjEnv(s)...)
	fjExpectOK(t, res)
	got := fjExpectOneWrite(t, s, http.MethodPatch, fjPullsPath+"/1")
	if fmt.Sprint(got) != fmt.Sprint(map[string]any{"title": "Add the feature"}) {
		t.Fatalf("PATCH payload = %v, want only the title without the WIP prefix", got)
	}
	var title any
	s.fjLocked(func() { title = s.pulls[0]["title"] })
	if title != "Add the feature" {
		t.Fatalf("title after ready = %q, want %q", title, "Add the feature")
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/1\n" {
		t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
	}
}

func TestForgejoReadyLeavesReadyPRAlone(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	s.fjLoadPulls("open-ready") // the branch's PR #7 has no WIP prefix, on the second page
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "ready"}), fjEnv(s)...)
	fjExpectOK(t, res)
	if writes := s.fjWrites(); len(writes) != 0 {
		t.Fatalf("writes = %+v for a PR that is already ready, want none", writes)
	}
	if res.Stdout != "https://forge.example/acme/widgets/pulls/7\n" {
		t.Fatalf("stdout = %q, want the PR's html_url", res.Stdout)
	}
}

func TestForgejoReadyWithoutPRFails(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "ready"}), fjEnv(s)...)
	if res.Code == 0 || !strings.HasPrefix(res.Stderr, "forgejo hook: ") || !strings.Contains(res.Stderr, "no open pull request from mill/g1/feature") {
		t.Fatalf("exit %d, stderr %q; want non-zero and a forgejo hook message naming the missing PR", res.Code, res.Stderr)
	}
	if writes := s.fjWrites(); len(writes) != 0 {
		t.Fatalf("writes = %+v without a PR, want none", writes)
	}
}

func TestForgejoStalePostsFailedMergeOrderStatus(t *testing.T) {
	fjRequireTools(t)
	s := fjNewServer(t, "acme", "widgets")
	res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "stale"}), fjEnv(s)...)
	fjExpectOK(t, res)
	if writes := s.fjWrites(); len(writes) != 1 {
		t.Fatalf("writes = %+v, want only the status", writes)
	}
	got := fjStatusWrites(t, s)
	want := map[string]any{"state": "failure", "context": "mill/merge-order", "description": "stale base: wait for mill to re-publish"}
	if len(got) != 1 || fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Fatalf("status writes = %v, want one %v", got, want)
	}
}

func TestForgejoStaleWarnsWhenStatusRefused(t *testing.T) {
	fjRequireTools(t)
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := fjNewServer(t, "acme", "widgets")
			s.fjLocked(func() { s.statusRefusal = code })
			res := fjRunHook(t, t.TempDir(), fjInput(t, map[string]any{"event": "stale"}), fjEnv(s)...)
			fjExpectOK(t, res)
			if got := fjStatusWrites(t, s); len(got) != 1 {
				t.Fatalf("status writes = %v, want one attempt", got)
			}
			for _, want := range []string{"forgejo hook: warning: ", "mill/merge-order", "0123456789abcdef0123456789abcdef01234567", fmt.Sprintf("HTTP %d", code), "write:repository"} {
				if !strings.Contains(res.Stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
				}
			}
		})
	}
}
