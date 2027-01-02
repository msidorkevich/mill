package hooks_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/testenv"
)

const ghScript = "github/pr.sh"

// ghRequest is one request the fake GitHub API received.
type ghRequest struct {
	Method string
	Path   string
	Head   string // the head query parameter, for pull request lookups
	Query  string // the raw query string
	Auth   string
	Body   map[string]any
}

// ghServer is a fake GitHub REST API for one repository.
type ghServer struct {
	t     *testing.T
	owner string
	repo  string
	srv   *httptest.Server

	mu       sync.Mutex
	open     map[string]int // review branch -> open PR number
	bodies   map[int]string // PR number -> body
	noRepo   bool           // GET /repos/{o}/{r} answers 404
	requests []ghRequest

	statuses      []map[string]any // combined status entries of every commit
	checkRuns     []map[string]any // check runs of every commit
	probeStatus   int              // answer to the permission probe POST (default 422)
	defaultStatus int              // when set, GET commits/main/status answers this code
	// statusPostStatus, when set, answers a status POST to a real SHA with this code.
	statusPostStatus int
	// statusProbeStatus answers the status POST to the all-zero SHA (default 422).
	statusProbeStatus int
	// prs are full pull request objects (any state) served to state=all lookups by head and
	// to the state=open listing without head.
	prs []map[string]any
	// jobLogs holds the log of each Actions job id; the logs endpoint redirects to a download
	// of it, like GitHub. A job without a log answers jobLogStatus (default 404).
	jobLogs      map[string]string
	jobLogStatus int
	// ghcUser is the login GET /user answers; ghcReview and ghcIssue hold the review and
	// conversation comments of each PR number; ghcReactions the reactions of each comment, keyed
	// "pulls/<id>" or "issues/<id>". All lists are paginated by per_page and page.
	ghcUser      string
	ghcReview    map[int][]map[string]any
	ghcIssue     map[int][]map[string]any
	ghcReactions map[string][]map[string]any
	// hmpLookupStatus, when set, answers the state=all lookup with this code.
	hmpLookupStatus int
	// readyPRs holds the PR numbers GET pulls/{n} reports as not drafts; every other PR is a draft.
	readyPRs map[int]bool
	// gqlPRs holds the GraphQL pullRequest of each PR number (isDraft, mergeable); a PR without
	// an entry is ready and MERGEABLE.
	gqlPRs map[int]map[string]any
	// workflowRuns are the Actions workflow runs served to GET actions/runs, filtered by the
	// head_sha query; rerunStatus, when set, answers each rerun POST with this code.
	workflowRuns []map[string]any
	rerunStatus  int
	// workflowRunsStatus, when set, answers GET actions/runs with this code.
	workflowRunsStatus int
	// runJobs holds the jobs response of each workflow run id, served to GET actions/runs/{id}/jobs;
	// a run without an entry has no jobs (total_count 0).
	runJobs map[int]map[string]any
	// annotations holds the annotations of each check run id; a run without an entry has none.
	annotations map[int][]map[string]any
}

func ghNewServer(t *testing.T, owner, repo string) *ghServer {
	t.Helper()
	s := &ghServer{t: t, owner: owner, repo: repo, open: map[string]int{}, bodies: map[int]string{}}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *ghServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := ghRequest{Method: r.Method, Path: r.URL.Path, Head: r.URL.Query().Get("head"), Query: r.URL.RawQuery, Auth: r.Header.Get("Authorization")}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		s.t.Errorf("read request body: %v", err)
	}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &req.Body); err != nil {
			s.t.Errorf("request body is not JSON: %v: %s", err, data)
		}
	}
	s.requests = append(s.requests, req)

	reply := func(status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if err := json.NewEncoder(w).Encode(v); err != nil {
			s.t.Errorf("write response: %v", err)
		}
	}
	if req.Auth != "Bearer test-token" {
		reply(http.StatusUnauthorized, map[string]string{"message": "Bad credentials"})
		return
	}
	repoPath := "/repos/" + s.owner + "/" + s.repo
	if r.Method == http.MethodGet && s.ghcServe(r, repoPath, reply) {
		return
	}
	pullsPath := repoPath + "/pulls"
	html := func(n int) string { return fmt.Sprintf("https://github.example/%s/%s/pull/%d", s.owner, s.repo, n) }
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/actions/jobs/") && strings.HasSuffix(r.URL.Path, "/logs"):
		job := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, repoPath+"/actions/jobs/"), "/logs")
		if _, ok := s.jobLogs[job]; !ok {
			code := s.jobLogStatus
			if code == 0 {
				code = http.StatusNotFound
			}
			reply(code, map[string]string{"message": "log unavailable"})
			return
		}
		http.Redirect(w, r, "/download/job-logs/"+job, http.StatusFound)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/download/job-logs/"):
		w.Header().Set("Content-Type", "text/plain")
		if _, err := io.WriteString(w, s.jobLogs[strings.TrimPrefix(r.URL.Path, "/download/job-logs/")]); err != nil {
			s.t.Errorf("write log: %v", err)
		}
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/check-runs/") && strings.HasSuffix(r.URL.Path, "/annotations"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, repoPath+"/check-runs/"), "%d", &id); err != nil {
			reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		list := s.annotations[id]
		if list == nil {
			list = []map[string]any{}
		}
		reply(http.StatusOK, list)
	case r.Method == http.MethodGet && r.URL.Path == repoPath+"/actions/runs":
		if s.workflowRunsStatus != 0 {
			reply(s.workflowRunsStatus, map[string]string{"message": "Server Error"})
			return
		}
		list := []map[string]any{}
		for _, run := range s.workflowRuns {
			if run["head_sha"] == r.URL.Query().Get("head_sha") {
				list = append(list, run)
			}
		}
		reply(http.StatusOK, map[string]any{"total_count": len(list), "workflow_runs": list})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/actions/runs/") && strings.HasSuffix(r.URL.Path, "/jobs"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, repoPath+"/actions/runs/"), "%d/jobs", &id); err != nil {
			reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		jobs, ok := s.runJobs[id]
		if !ok {
			jobs = map[string]any{"total_count": 0, "jobs": []map[string]any{}}
		}
		reply(http.StatusOK, jobs)
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, repoPath+"/actions/runs/") && (strings.HasSuffix(r.URL.Path, "/rerun-failed-jobs") || strings.HasSuffix(r.URL.Path, "/rerun")):
		if s.rerunStatus != 0 {
			reply(s.rerunStatus, map[string]string{"message": "Resource not accessible by personal access token"})
			return
		}
		reply(http.StatusCreated, map[string]any{})
	case r.Method == http.MethodGet && r.URL.Path == repoPath:
		if s.noRepo {
			reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		reply(http.StatusOK, map[string]string{"full_name": s.owner + "/" + s.repo, "default_branch": "main"})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/commits/") && strings.HasSuffix(r.URL.Path, "/status"):
		if s.defaultStatus != 0 && r.URL.Path == repoPath+"/commits/main/status" {
			reply(s.defaultStatus, map[string]string{"message": "Resource not accessible by personal access token"})
			return
		}
		list := s.statuses
		if list == nil {
			list = []map[string]any{}
		}
		reply(http.StatusOK, map[string]any{"state": "pending", "statuses": list})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/commits/") && strings.HasSuffix(r.URL.Path, "/check-runs"):
		list := s.checkRuns
		if list == nil {
			list = []map[string]any{}
		}
		reply(http.StatusOK, map[string]any{"total_count": len(list), "check_runs": list})
	case r.Method == http.MethodGet && r.URL.Path == pullsPath && r.URL.Query().Get("state") == "all":
		if s.hmpLookupStatus != 0 {
			reply(s.hmpLookupStatus, map[string]string{"message": "lookup failed"})
			return
		}
		branch, ok := strings.CutPrefix(req.Head, s.owner+":")
		list := []map[string]any{}
		for _, pr := range s.prs {
			if ok && bbDig(pr, "head", "ref") == branch {
				list = append(list, pr)
			}
		}
		reply(http.StatusOK, list)
	case r.Method == http.MethodGet && r.URL.Path == pullsPath && req.Head == "" && r.URL.Query().Get("state") == "open":
		list := []map[string]any{}
		for _, pr := range s.prs {
			if pr["state"] == "open" {
				list = append(list, pr)
			}
		}
		reply(http.StatusOK, list)
	case r.Method == http.MethodGet && r.URL.Path == pullsPath:
		if r.URL.Query().Get("state") != "open" {
			reply(http.StatusUnprocessableEntity, map[string]string{"message": "state=open expected"})
			return
		}
		branch, ok := strings.CutPrefix(req.Head, s.owner+":")
		var list []map[string]any
		if n, found := s.open[branch]; ok && found {
			list = append(list, map[string]any{"number": n, "html_url": html(n)})
		}
		if list == nil {
			list = []map[string]any{}
		}
		reply(http.StatusOK, list)
	case r.Method == http.MethodPost && r.URL.Path == pullsPath:
		head, _ := req.Body["head"].(string)
		if strings.HasPrefix(head, "mill-permission-probe-") {
			code := s.probeStatus
			if code == 0 {
				code = http.StatusUnprocessableEntity
			}
			reply(code, map[string]string{"message": "probe answer"})
			return
		}
		n := 100 + len(s.open)
		s.open[head] = n
		if body, ok := req.Body["body"].(string); ok {
			s.bodies[n] = body
		}
		reply(http.StatusCreated, map[string]any{"number": n, "html_url": html(n)})
	case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, pullsPath+"/"):
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "%d", &n); err != nil {
			reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		if body, ok := req.Body["body"].(string); ok {
			s.bodies[n] = body
		}
		reply(http.StatusOK, map[string]any{"number": n, "html_url": html(n)})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/"):
		var n int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "%d", &n); err != nil {
			reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
			return
		}
		reply(http.StatusOK, map[string]any{"number": n, "html_url": html(n), "body": s.bodies[n], "draft": !s.readyPRs[n],
			"node_id": fmt.Sprintf("PR_node%d", n)})
	case r.Method == http.MethodPost && r.URL.Path == "/graphql" && strings.Contains(fmt.Sprint(req.Body["query"]), "pullRequest(number"):
		vars, _ := req.Body["variables"].(map[string]any)
		n, _ := vars["n"].(float64)
		pr, ok := s.gqlPRs[int(n)]
		if !ok {
			pr = map[string]any{"isDraft": false, "mergeable": "MERGEABLE"}
		}
		reply(http.StatusOK, map[string]any{"data": map[string]any{"repository": map[string]any{"pullRequest": pr}}})
	case r.Method == http.MethodPost && r.URL.Path == "/graphql":
		reply(http.StatusOK, map[string]any{"data": map[string]any{"markPullRequestReadyForReview": map[string]any{
			"pullRequest": map[string]any{"isDraft": false}}}})
	case r.Method == http.MethodPost && r.URL.Path == repoPath+"/statuses/"+ghZeroSHA:
		code := s.statusProbeStatus
		if code == 0 {
			code = http.StatusUnprocessableEntity
		}
		reply(code, map[string]string{"message": "No commit found for SHA: " + ghZeroSHA})
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, repoPath+"/statuses/"):
		if s.statusPostStatus != 0 {
			reply(s.statusPostStatus, map[string]string{"message": "Resource not accessible by personal access token"})
			return
		}
		reply(http.StatusCreated, map[string]any{"state": req.Body["state"], "context": req.Body["context"]})
	default:
		reply(http.StatusNotFound, map[string]string{"message": "Not Found"})
	}
}

// ghLocked runs f with the server's mutex held: tests set scripted state through it.
func (s *ghServer) ghLocked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// ghOpen returns a copy of the open pull requests.
func (s *ghServer) ghOpen() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.open)
}

func (s *ghServer) recorded() []ghRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]ghRequest(nil), s.requests...)
}

// ghOnly returns the recorded requests with the given method.
func (s *ghServer) ghOnly(method string) []ghRequest {
	var out []ghRequest
	for _, r := range s.recorded() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// ghRequireTools skips the test when the script's tools are not installed.
func ghRequireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range append([]string{"sh", "curl", "jq"}, tools...) {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found on PATH: the GitHub hook tests need sh, curl and jq", tool)
		}
	}
}

// ghResult is the outcome of one hook run.
type ghResult struct {
	Stdout, Stderr string
	Code           int
}

// ghRunHook runs the script with stdin, a minimal environment plus env, in dir.
func ghRunHook(t *testing.T, dir, stdin string, env ...string) ghResult {
	t.Helper()
	script := embeddedScriptFile(t, ghScript)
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
	res := ghResult{Code: 0}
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

// ghInput builds a mill/hook@1 document; extra fields override the defaults.
func ghInput(t *testing.T, extra map[string]any) string {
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
		"remote_url":    "git@github.com:acme/widgets.git",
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

func ghEnv(s *ghServer) []string {
	return []string{"MILL_GITHUB_API=" + s.srv.URL, "GITHUB_TOKEN=test-token"}
}

func ghExpectSuccess(t *testing.T, res ghResult, wantURL string) {
	t.Helper()
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	if got := strings.TrimSpace(res.Stdout); got != wantURL {
		t.Fatalf("stdout = %q, want the PR url %q", got, wantURL)
	}
}

func TestGitHubScriptUsesOnlyGitCurlAndJq(t *testing.T) {
	src := string(embeddedScript(t, ghScript))
	if !strings.HasPrefix(src, "#!/bin/sh\n") {
		t.Fatalf("%s must start with #!/bin/sh", ghScript)
	}
	for _, forbidden := range []string{"gh ", "python", "perl", "node ", "wget", "ruby"} {
		for _, line := range strings.Split(src, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, forbidden) {
				t.Errorf("%s uses %q: only sh, git, curl and jq are allowed: %s", ghScript, forbidden, line)
			}
		}
	}
}

func TestGitHubCreatesDraftPRWhenNoneIsOpen(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), ghEnv(s)...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/100")

	gets := s.ghOnly(http.MethodGet)
	if len(gets) != 1 || gets[0].Head != "acme:mill/g1/feature" {
		t.Fatalf("lookups = %+v, want one GET with head acme:mill/g1/feature", gets)
	}
	posts := s.ghOnly(http.MethodPost)
	if len(posts) != 1 {
		t.Fatalf("POSTs = %+v, want exactly one", posts)
	}
	b := posts[0].Body
	if b["draft"] != true || b["head"] != "mill/g1/feature" || b["base"] != "main" ||
		b["title"] != "Add the feature" || b["body"] != "Implements the feature." {
		t.Fatalf("create body = %v, want draft PR from mill/g1/feature into main", b)
	}
	if p := s.ghOnly(http.MethodPatch); len(p) != 0 {
		t.Fatalf("PATCHes = %+v, want none on create", p)
	}
}

func TestGitHubUpdatesExistingPRWithoutDuplicate(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "update", "title": "New title"}), ghEnv(s)...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/7")

	if posts := s.ghOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v, want none when a PR is open", posts)
	}
	patches := s.ghOnly(http.MethodPatch)
	if len(patches) != 1 || patches[0].Path != "/repos/acme/widgets/pulls/7" {
		t.Fatalf("PATCHes = %+v, want one to /repos/acme/widgets/pulls/7", patches)
	}
	if b := patches[0].Body; b["title"] != "New title" || b["base"] != "main" || b["body"] != "Implements the feature." {
		t.Fatalf("update body = %v", b)
	}
}

func TestGitHubSecondRunUpdatesWhatFirstCreated(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	dir := t.TempDir()
	ghExpectSuccess(t, ghRunHook(t, dir, ghInput(t, nil), ghEnv(s)...), "https://github.example/acme/widgets/pull/100")
	ghExpectSuccess(t, ghRunHook(t, dir, ghInput(t, nil), ghEnv(s)...), "https://github.example/acme/widgets/pull/100")
	if posts, patches := s.ghOnly(http.MethodPost), s.ghOnly(http.MethodPatch); len(posts) != 1 || len(patches) != 1 {
		t.Fatalf("POSTs = %d, PATCHes = %d; want 1 and 1", len(posts), len(patches))
	}
}

func TestGitHubUpdateRetargetsToNewBase(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/child"] = 12 })
	in := ghInput(t, map[string]any{
		"event":         "update",
		"review_branch": "mill/g1/child",
		"base_branch":   "main",
		"previous_base": "mill/g1/parent",
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/12")
	patches := s.ghOnly(http.MethodPatch)
	if len(patches) != 1 || patches[0].Body["base"] != "main" {
		t.Fatalf("PATCHes = %+v, want one setting base main", patches)
	}
}

func TestGitHubStackedBodyNamesParentPR(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/parent"] = 41 })
	in := ghInput(t, map[string]any{
		"review_branch":        "mill/g1/child",
		"base_branch":          "mill/g1/parent",
		"parent_task_id":       "g1/parent",
		"parent_review_branch": "mill/g1/parent",
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/101")
	posts := s.ghOnly(http.MethodPost)
	if len(posts) != 1 {
		t.Fatalf("POSTs = %+v, want one", posts)
	}
	want := "Stacked on #41: merge that first\n\nImplements the feature."
	if b := posts[0].Body; b["body"] != want || b["base"] != "mill/g1/parent" {
		t.Fatalf("create body = %v, want body %q and base mill/g1/parent", b, want)
	}
}

func TestGitHubStackedBodyNamesParentBranchWithoutPR(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	in := ghInput(t, map[string]any{
		"review_branch":        "mill/g1/child",
		"base_branch":          "mill/g1/parent",
		"parent_review_branch": "mill/g1/parent",
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/100")
	want := "Stacked on mill/g1/parent\n\nImplements the feature."
	if posts := s.ghOnly(http.MethodPost); len(posts) != 1 || posts[0].Body["body"] != want {
		t.Fatalf("POSTs = %+v, want one with body %q", posts, want)
	}
}

func TestGitHubResolvesOwnerRepoFromRemoteURL(t *testing.T) {
	ghRequireTools(t)
	for _, url := range []string{
		"git@github.com:acme/widgets.git",
		"git@github.com:acme/widgets",
		"https://github.com/acme/widgets",
		"https://github.com/acme/widgets.git",
	} {
		t.Run(url, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"remote_url": url}), ghEnv(s)...)
			ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/100")
			for _, r := range s.recorded() {
				if !strings.HasPrefix(r.Path, "/repos/acme/widgets/") {
					t.Fatalf("request to %s, want /repos/acme/widgets/...", r.Path)
				}
			}
		})
	}
}

func TestGitHubMissingTokenFailsWithWhatToSet(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), "MILL_GITHUB_API="+s.srv.URL)
	if res.Code != 1 {
		t.Fatalf("exit %d, want 1\nstderr: %s", res.Code, res.Stderr)
	}
	if !strings.Contains(res.Stderr, "set GITHUB_TOKEN and list it in hook_env") {
		t.Fatalf("stderr = %q, want what to set", res.Stderr)
	}
	if n := len(s.recorded()); n != 0 {
		t.Fatalf("%d requests without a token, want none", n)
	}
}

func TestGitHubHTTPErrorReportsStatusAndMessage(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), "MILL_GITHUB_API="+s.srv.URL, "GITHUB_TOKEN=wrong")
	if res.Code == 0 {
		t.Fatalf("exit 0 on HTTP 401, want non-zero; stdout: %s", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "401") || !strings.Contains(res.Stderr, "Bad credentials") {
		t.Fatalf("stderr = %q, want the status and the message", res.Stderr)
	}
	if posts := s.ghOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v after a failed lookup, want none", posts)
	}
}

// ghGitRepo makes a temporary git repository whose origin is url.
func ghGitRepo(t *testing.T, url string) string {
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

func TestGitHubCheckModeSucceedsWithRepositoryAccess(t *testing.T) {
	ghRequireTools(t, "git")
	s := ghNewServer(t, "acme", "widgets")
	dir := ghGitRepo(t, "https://github.com/acme/widgets.git")
	res := ghRunHook(t, dir, "", append(ghEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	reqs := s.recorded()
	if len(reqs) != 3 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/repos/acme/widgets" ||
		reqs[1].Method != http.MethodPost || reqs[2].Method != http.MethodPost ||
		reqs[2].Path != "/repos/acme/widgets/statuses/"+ghZeroSHA {
		t.Fatalf("requests = %+v, want GET /repos/acme/widgets and the two permission probes", reqs)
	}
}

func TestGitHubCheckModeFailsWithoutRepositoryAccess(t *testing.T) {
	ghRequireTools(t, "git")
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.noRepo = true })
	dir := ghGitRepo(t, "git@github.com:acme/widgets.git")
	res := ghRunHook(t, dir, "", append(ghEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code == 0 {
		t.Fatalf("exit 0 without repository access, want non-zero")
	}
	if !strings.Contains(res.Stderr, "404") || !strings.Contains(res.Stderr, "Not Found") {
		t.Fatalf("stderr = %q, want the status and the message", res.Stderr)
	}
	if n := len(s.ghOnly(http.MethodPost)) + len(s.ghOnly(http.MethodPatch)); n != 0 {
		t.Fatalf("check mode changed %d PRs, want none", n)
	}
}

func TestGitHubCheckModeFailsWithoutToken(t *testing.T) {
	ghRequireTools(t, "git")
	s := ghNewServer(t, "acme", "widgets")
	dir := ghGitRepo(t, "git@github.com:acme/widgets.git")
	res := ghRunHook(t, dir, "", "MILL_GITHUB_API="+s.srv.URL, "MILL_HOOK_CHECK=1")
	if res.Code != 1 || !strings.Contains(res.Stderr, "set GITHUB_TOKEN and list it in hook_env") {
		t.Fatalf("exit %d, stderr %q; want 1 and what to set", res.Code, res.Stderr)
	}
}

func TestGitHubCheckModeFailsWithoutTools(t *testing.T) {
	ghRequireTools(t)
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	// A PATH holding only sh: curl and jq are missing.
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	script := embeddedScriptFile(t, ghScript)
	cmd := exec.Command(sh, script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + bin, "GITHUB_TOKEN=test-token", "MILL_HOOK_CHECK=1", "TMPDIR=" + t.TempDir()}
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("check passed without curl and jq: %s", out)
	}
	if !strings.Contains(string(out), "curl not found") {
		t.Fatalf("output = %q, want the missing tool named", out)
	}
}

func TestGitHubScriptPassesShellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not found on PATH")
	}
	cmd := exec.Command("shellcheck", "-s", "sh", ghScript)
	cmd.Dir = embeddedScriptDir(t, ghScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shellcheck -s sh %s: %v\n%s", ghScript, err, out)
	}
}

func TestGitHubHookKeepsTokenOffCurlArgs(t *testing.T) {
	ghRequireTools(t)
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	// A fake curl first on PATH: it records each argument on its own line, then runs the real one.
	bin := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "curl-args")
	fake := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\n' \"$a\" >>'" + argsFile + "'; done\nexec '" + realCurl + "' \"$@\"\n"
	testenv.WriteExecutable(t, filepath.Join(bin, "curl"), []byte(fake))
	s := ghNewServer(t, "acme", "widgets")
	env := append(ghEnv(s), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), env...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/100")

	data, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("the fake curl recorded nothing: %v", err)
	}
	if !strings.Contains(string(data), s.srv.URL) {
		t.Fatalf("recorded curl args do not name the server %s: the fake curl was not used\n%s", s.srv.URL, data)
	}
	for _, arg := range strings.Split(string(data), "\n") {
		if strings.Contains(arg, "test-token") {
			t.Errorf("curl argument %q contains the token", arg)
		}
	}
	reqs := s.recorded()
	if len(reqs) != 2 {
		t.Fatalf("requests = %+v, want a lookup and a create", reqs)
	}
	for _, r := range reqs {
		if r.Auth != "Bearer test-token" {
			t.Errorf("%s %s: Authorization = %q, want %q", r.Method, r.Path, r.Auth, "Bearer test-token")
		}
	}
}

// ghStatusDoc is the mill/status@1 object the status event prints.
type ghStatusDoc struct {
	Schema string `json:"schema"`
	State  string `json:"state"`
	URL    string `json:"url"`
	Checks []struct {
		Name    string  `json:"name"`
		URL     string  `json:"url"`
		State   string  `json:"state"`
		Summary string  `json:"summary"`
		Log     *string `json:"log"`
	} `json:"checks"`
}

// ghRunStatus runs the status event and decodes its stdout, which must hold exactly one object.
func ghRunStatus(t *testing.T, s *ghServer, env ...string) ghStatusDoc {
	t.Helper()
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), append(ghEnv(s), env...)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	dec := json.NewDecoder(strings.NewReader(res.Stdout))
	var doc ghStatusDoc
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, res.Stdout)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON value:\n%s", res.Stdout)
	}
	if doc.Schema != "mill/status@1" {
		t.Fatalf("schema = %q, want mill/status@1", doc.Schema)
	}
	return doc
}

const ghSHA = "0123456789abcdef0123456789abcdef01234567"

// ghZeroSHA is the commit the check mode's status-write probe posts to: no repository holds it.
const ghZeroSHA = "0000000000000000000000000000000000000000"

func TestGhStatusFailedCheckRunReportsFailureWithSummaryAndPR(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/feature"] = 9 })
	long := strings.Repeat("é", 1500) // 3000 bytes
	s.ghLocked(func() {
		s.checkRuns = []map[string]any{
			{"name": "build", "status": "completed", "conclusion": "success", "html_url": "https://github.example/runs/1"},
			{"name": "test", "status": "completed", "conclusion": "failure", "html_url": "https://github.example/runs/2",
				"output": map[string]any{"title": "2 tests failed", "summary": long}},
		}
	})
	doc := ghRunStatus(t, s)
	if doc.State != "failure" {
		t.Fatalf("state = %q, want failure", doc.State)
	}
	if doc.URL != "https://github.example/acme/widgets/pull/9" {
		t.Fatalf("url = %q, want the open PR's html_url", doc.URL)
	}
	if len(doc.Checks) != 2 {
		t.Fatalf("checks = %+v, want both runs", doc.Checks)
	}
	c := doc.Checks[1]
	if c.Name != "test" || c.URL != "https://github.example/runs/2" || c.State != "failure" {
		t.Fatalf("failed check = %+v, want test with its html_url and state failure", c)
	}
	if !strings.HasPrefix(c.Summary, "2 tests failed\né") {
		t.Fatalf("summary = %q, want the output title, a newline, then the summary", c.Summary[:min(40, len(c.Summary))])
	}
	if n := len(c.Summary); n > 2048 || n < 2046 {
		t.Fatalf("summary is %d bytes, want cut to 2048", n)
	}
	if !utf8.ValidString(c.Summary) {
		t.Fatalf("summary was cut inside a character")
	}
	if doc.Checks[0].State != "success" || doc.Checks[0].Summary != "" {
		t.Fatalf("passing check = %+v, want success without a summary", doc.Checks[0])
	}
	var commitPaths []string
	for _, r := range s.ghOnly(http.MethodGet) {
		if strings.Contains(r.Path, "/commits/") {
			commitPaths = append(commitPaths, r.Path)
		}
	}
	want := []string{"/repos/acme/widgets/commits/" + ghSHA + "/status", "/repos/acme/widgets/commits/" + ghSHA + "/check-runs"}
	if strings.Join(commitPaths, " ") != strings.Join(want, " ") {
		t.Fatalf("commit requests = %v, want %v", commitPaths, want)
	}
}

func TestGhStatusStates(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		name     string
		statuses []map[string]any
		runs     []map[string]any
		want     string
	}{
		{"mixed pending and success is pending",
			[]map[string]any{{"context": "ci/lint", "state": "success", "target_url": "https://ci.example/1"}},
			[]map[string]any{{"name": "test", "status": "in_progress", "conclusion": nil}},
			"pending"},
		{"pending status is pending",
			[]map[string]any{{"context": "ci/lint", "state": "pending"}},
			[]map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
			"pending"},
		{"all success is success",
			[]map[string]any{{"context": "ci/lint", "state": "success"}},
			[]map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
			"success"},
		{"nothing is none", nil, nil, "none"},
		{"status error is failure",
			[]map[string]any{{"context": "ci/deploy", "state": "error", "target_url": "https://ci.example/2"}},
			[]map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}},
			"failure"},
		{"timed out run is failure", nil,
			[]map[string]any{{"name": "test", "status": "completed", "conclusion": "timed_out"}},
			"failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.statuses, s.checkRuns = tc.statuses, tc.runs })
			doc := ghRunStatus(t, s)
			if doc.State != tc.want {
				t.Fatalf("state = %q, want %q (checks %+v)", doc.State, tc.want, doc.Checks)
			}
			if got, want := len(doc.Checks), len(tc.statuses)+len(tc.runs); got != want {
				t.Fatalf("checks = %+v, want %d entries", doc.Checks, want)
			}
			if doc.URL != "" {
				t.Fatalf("url = %q without an open PR, want none", doc.URL)
			}
		})
	}
}

func TestGhStatusListsStatusContextAndTargetURL(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.statuses = []map[string]any{{"context": "ci/deploy", "state": "error", "target_url": "https://ci.example/2"}}
	})
	doc := ghRunStatus(t, s)
	if len(doc.Checks) != 1 || doc.Checks[0].Name != "ci/deploy" || doc.Checks[0].URL != "https://ci.example/2" ||
		doc.Checks[0].State != "failure" {
		t.Fatalf("checks = %+v, want ci/deploy with its target_url, state failure", doc.Checks)
	}
}

func TestGhStatusEventFromEnvironment(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), append(ghEnv(s), "MILL_HOOK_EVENT=status")...)
	if res.Code != 0 || !strings.Contains(res.Stdout, `"mill/status@1"`) {
		t.Fatalf("exit %d, stdout %q; want a mill/status@1 object\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	if posts := s.ghOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v on the status event, want none", posts)
	}
}

func ghRunCheck(t *testing.T, s *ghServer, env ...string) ghResult {
	t.Helper()
	ghRequireTools(t, "git")
	dir := ghGitRepo(t, "git@github.com:acme/widgets.git")
	return ghRunHook(t, dir, "", append(append(ghEnv(s), "MILL_HOOK_CHECK=1"), env...)...)
}

func TestGhCheckPassesWhenProbeGets422(t *testing.T) {
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunCheck(t, s)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	if !strings.Contains(res.Stdout, "token may create pull requests") {
		t.Fatalf("stdout = %q, want the write check reported", res.Stdout)
	}
	posts := s.ghOnly(http.MethodPost)
	if len(posts) != 2 || posts[0].Path != "/repos/acme/widgets/pulls" {
		t.Fatalf("POSTs = %+v, want one probe to /repos/acme/widgets/pulls and the status probe", posts)
	}
	head, _ := posts[0].Body["head"].(string)
	if !strings.HasPrefix(head, "mill-permission-probe-") || len(head) <= len("mill-permission-probe-") || posts[0].Body["base"] != "main" {
		t.Fatalf("probe body = %v, want head mill-permission-probe-<random> and base main", posts[0].Body)
	}
	if open := s.ghOpen(); len(open) != 0 {
		t.Fatalf("open PRs = %v after the probe, want none", open)
	}
}

func TestGhCheckFailsWhenTokenCannotCreatePulls(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.probeStatus = code })
			res := ghRunCheck(t, s)
			if res.Code == 0 {
				t.Fatalf("exit 0 with HTTP %d from the probe, want non-zero", code)
			}
			want := "the token cannot create pull requests: give it Pull requests: Read and write on acme/widgets"
			if !strings.Contains(res.Stderr, want) {
				t.Fatalf("stderr = %q, want %q", res.Stderr, want)
			}
		})
	}
}

func TestGhCheckFailsOnUnexpectedProbeStatus(t *testing.T) {
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.probeStatus = http.StatusInternalServerError })
	res := ghRunCheck(t, s)
	if res.Code == 0 || !strings.Contains(res.Stderr, "500") {
		t.Fatalf("exit %d, stderr %q; want a failure naming HTTP 500", res.Code, res.Stderr)
	}
}

func TestGhCheckStatusEventFailsWhenStatusesAreRefused(t *testing.T) {
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.defaultStatus = http.StatusForbidden })
	res := ghRunCheck(t, s, "MILL_HOOK_EVENT=status")
	if res.Code == 0 {
		t.Fatalf("exit 0 when commit statuses are refused, want non-zero")
	}
	for _, want := range []string{"403", "Commit statuses: Read", "Checks: Read", "acme/widgets"} {
		if !strings.Contains(res.Stderr, want) {
			t.Fatalf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

func TestGhCheckStatusEventPassesWhenStatusesAreReadable(t *testing.T) {
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunCheck(t, s, "MILL_HOOK_EVENT=status")
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	var read bool
	for _, r := range s.ghOnly(http.MethodGet) {
		read = read || r.Path == "/repos/acme/widgets/commits/main/status"
	}
	if !read {
		t.Fatalf("requests = %+v, want GET commits/main/status", s.recorded())
	}
}

func TestGhDraftDefaultAndDisabled(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		env  []string
		want bool
	}{
		{nil, true},
		{[]string{"MILL_GITHUB_DRAFT=1"}, true},
		{[]string{"MILL_GITHUB_DRAFT=0"}, false},
	} {
		t.Run(fmt.Sprint(tc.env), func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			res := ghRunHook(t, t.TempDir(), ghInput(t, nil), append(ghEnv(s), tc.env...)...)
			ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/100")
			posts := s.ghOnly(http.MethodPost)
			if len(posts) != 1 || posts[0].Body["draft"] != tc.want {
				t.Fatalf("POSTs = %+v, want one with draft %v", posts, tc.want)
			}
		})
	}
}

func TestGitHubStatusForCIProbeSkipsPRLookup(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		// An open PR from the branch must not be looked up or reported.
		s.open["mill/g1/ci-probe"] = 4
		s.checkRuns = []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}
	})
	in := ghInput(t, map[string]any{"event": "status", "ci_probe": true, "task_id": "", "title": "",
		"description": "", "review_branch": "mill/g1/ci-probe"})
	res := ghRunHook(t, t.TempDir(), in, ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, res.Stdout)
	}
	if doc["schema"] != "mill/status@1" || doc["state"] != "success" {
		t.Fatalf("stdout = %s, want a mill/status@1 object with state success", res.Stdout)
	}
	if url, ok := doc["url"]; !ok || url != "" {
		t.Fatalf("url = %v (present %t), want \"\" for a CI probe", url, ok)
	}
	var paths []string
	for _, r := range s.recorded() {
		if strings.HasSuffix(r.Path, "/pulls") {
			t.Fatalf("request %s %s?head=%s: a CI probe must not list pull requests", r.Method, r.Path, r.Head)
		}
		paths = append(paths, r.Path)
	}
	want := []string{"/repos/acme/widgets/commits/" + ghSHA + "/status", "/repos/acme/widgets/commits/" + ghSHA + "/check-runs",
		"/repos/acme/widgets/actions/runs"}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Fatalf("requests = %v, want %v", paths, want)
	}
}

// ghExpectNoDraftChange fails when a PATCH of a pull request carries the draft flag.
func ghExpectNoDraftChange(t *testing.T, s *ghServer) {
	t.Helper()
	for _, p := range s.ghOnly(http.MethodPatch) {
		if _, ok := p.Body["draft"]; ok {
			t.Errorf("PATCH %s sets draft: %v; the hook must never change the draft flag", p.Path, p.Body)
		}
	}
}

// ghStatusPosts returns the commit statuses the hook posted.
func ghStatusPosts(s *ghServer) []ghRequest {
	var out []ghRequest
	for _, r := range s.ghOnly(http.MethodPost) {
		if strings.HasPrefix(r.Path, "/repos/acme/widgets/statuses/") {
			out = append(out, r)
		}
	}
	return out
}

func TestGitHubMergeFirstChecklistOnPublish(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/parent"] = 41 })
	in := ghInput(t, map[string]any{
		"review_branch":        "mill/g1/child",
		"base_branch":          "mill/g1/parent",
		"parent_task_id":       "g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first": []map[string]any{
			{"task_id": "g1/base", "review_branch": "mill/g1/base", "pr_url": "https://github.example/acme/widgets/pull/40", "pr_number": 40, "landed": true},
			{"task_id": "g1/parent", "review_branch": "mill/g1/parent", "pr_url": "https://github.example/acme/widgets/pull/41", "pr_number": 41, "landed": false},
			{"task_id": "g1/other", "review_branch": "mill/g1/other", "pr_url": "", "pr_number": 0, "landed": false},
		},
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/101")
	var creates []ghRequest
	for _, p := range s.ghOnly(http.MethodPost) {
		if p.Path == "/repos/acme/widgets/pulls" {
			creates = append(creates, p)
		}
	}
	if len(creates) != 1 {
		t.Fatalf("PR creates = %+v, want one", creates)
	}
	want := "Stacked on #41: merge that first\n\nImplements the feature.\n\n## Merge first\n\n" +
		"- [x] Merge #40 (g1/base) first\n" +
		"- [ ] Merge #41 (g1/parent) first\n" +
		"- [ ] Merge mill/g1/other (g1/other) first"
	if b := creates[0].Body; b["body"] != want || b["draft"] != true {
		t.Fatalf("create body = %q (draft %v), want body\n%q\nand a draft", b["body"], b["draft"], want)
	}
	ghExpectNoDraftChange(t, s)
}

func TestGitHubMergeFirstTicksLandedParentOnUpdate(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	old := "Edited by the operator.\r\n\r\n## Merge first\r\n\r\n" +
		"- [ ] Merge #41 (g1/parent) first\r\n" +
		"- [ ] Merge #42 (g1/sibling) first\r\n" +
		"- [x] Merge #43 (g1/done) first\r\n" +
		"Trailing note: - [ ] Merge #41 (g1/parent) first"
	s.ghLocked(func() {
		s.open["mill/g1/child"] = 12
		s.bodies[12] = old
	})
	in := ghInput(t, map[string]any{
		"event":         "update",
		"review_branch": "mill/g1/child",
		"base_branch":   "main",
		"previous_base": "mill/g1/parent",
		"merge_first": []map[string]any{
			{"task_id": "g1/parent", "review_branch": "mill/g1/parent", "pr_url": "", "pr_number": 41, "landed": true},
			{"task_id": "g1/sibling", "review_branch": "mill/g1/sibling", "pr_url": "", "pr_number": 42, "landed": false},
			// Reported unlanded, but the line is ticked already: the hook never unticks it.
			{"task_id": "g1/done", "review_branch": "mill/g1/done", "pr_url": "", "pr_number": 43, "landed": false},
		},
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/12")

	gotRead := false
	for _, g := range s.ghOnly(http.MethodGet) {
		gotRead = gotRead || g.Path == "/repos/acme/widgets/pulls/12"
	}
	if !gotRead {
		t.Errorf("the hook did not read the PR body with GET /repos/acme/widgets/pulls/12")
	}
	patches := s.ghOnly(http.MethodPatch)
	if len(patches) != 1 || patches[0].Path != "/repos/acme/widgets/pulls/12" {
		t.Fatalf("PATCHes = %+v, want one to /repos/acme/widgets/pulls/12", patches)
	}
	want := "Edited by the operator.\r\n\r\n## Merge first\r\n\r\n" +
		"- [x] Merge #41 (g1/parent) first\r\n" +
		"- [ ] Merge #42 (g1/sibling) first\r\n" +
		"- [x] Merge #43 (g1/done) first\r\n" +
		"Trailing note: - [ ] Merge #41 (g1/parent) first"
	if b := patches[0].Body; b["body"] != want || b["base"] != "main" {
		t.Fatalf("PATCH body = %q (base %v), want\n%q\nand base main", b["body"], b["base"], want)
	}
	ghExpectNoDraftChange(t, s)

	// A second update finds nothing left to tick and leaves the body alone.
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/12")
	patches = s.ghOnly(http.MethodPatch)
	if len(patches) != 2 {
		t.Fatalf("PATCHes = %+v, want a second one for base and title", patches)
	}
	if b, ok := patches[1].Body["body"]; ok {
		t.Fatalf("second PATCH sends body %q, want no body when nothing changed", b)
	}
	if got := s.bodies[12]; got != want {
		t.Fatalf("PR body = %q, want %q", got, want)
	}
	ghExpectNoDraftChange(t, s)
}

func TestGitHubMergeOrderStatusPendingThenSuccess(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/parent"] = 41
		s.open["mill/g1/sibling"] = 42
	})
	sha := "0123456789abcdef0123456789abcdef01234567"
	items := func(parentLanded bool) []map[string]any {
		return []map[string]any{
			{"task_id": "g1/parent", "review_branch": "mill/g1/parent", "pr_url": "", "pr_number": 41, "landed": parentLanded},
			{"task_id": "g1/sibling", "review_branch": "mill/g1/sibling", "pr_url": "", "pr_number": 42, "landed": false},
		}
	}
	stacked := ghInput(t, map[string]any{
		"review_branch":        "mill/g1/child",
		"base_branch":          "mill/g1/parent",
		"parent_task_id":       "g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first":          items(false),
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), stacked, ghEnv(s)...), "https://github.example/acme/widgets/pull/102")
	posts := ghStatusPosts(s)
	if len(posts) != 1 || posts[0].Path != "/repos/acme/widgets/statuses/"+sha {
		t.Fatalf("status POSTs = %+v, want one to /repos/acme/widgets/statuses/%s", posts, sha)
	}
	if b := posts[0].Body; b["context"] != "mill/merge-order" || b["state"] != "pending" || b["description"] != "waits for #41, #42" {
		t.Fatalf("stacked status = %v, want mill/merge-order pending \"waits for #41, #42\"", b)
	}

	retargeted := ghInput(t, map[string]any{
		"event":         "update",
		"review_branch": "mill/g1/child",
		"base_branch":   "main",
		"previous_base": "mill/g1/parent",
		"merge_first":   items(true),
	})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), retargeted, ghEnv(s)...), "https://github.example/acme/widgets/pull/102")
	posts = ghStatusPosts(s)
	if len(posts) != 2 {
		t.Fatalf("status POSTs = %+v, want a second one after the update", posts)
	}
	if b := posts[1].Body; b["context"] != "mill/merge-order" || b["state"] != "success" {
		t.Fatalf("retargeted status = %v, want mill/merge-order success", b)
	}
	ghExpectNoDraftChange(t, s)
}

// ghPR is a full pull request object of the fake API.
func ghPR(n int, state, head, base string, merged bool) map[string]any {
	pr := map[string]any{
		"number":    n,
		"state":     state,
		"title":     fmt.Sprintf("PR %d", n),
		"html_url":  fmt.Sprintf("https://github.example/acme/widgets/pull/%d", n),
		"head":      map[string]any{"ref": head},
		"base":      map[string]any{"ref": base},
		"merged_at": nil,
	}
	if merged {
		pr["merged_at"] = "2026-12-01T10:00:00Z"
	}
	return pr
}

// ghQuery builds a mill/forge-query@1 document for event; extra fields are added.
func ghQuery(t *testing.T, event string, extra map[string]any) string {
	t.Helper()
	doc := map[string]any{
		"schema":      "mill/forge-query@1",
		"event":       event,
		"remote":      "origin",
		"remote_url":  "git@github.com:acme/widgets.git",
		"base_branch": "main",
	}
	maps.Copy(doc, extra)
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// prStateDoc is the mill/pr-state@1 object both hooks print.
type prStateDoc struct {
	Schema string `json:"schema"`
	Number int    `json:"number"`
	State  string `json:"state"`
	Target string `json:"target"`
	URL    string `json:"url"`
}

// prListDoc is the mill/pr-list@1 object both hooks print.
type prListDoc struct {
	Schema string `json:"schema"`
	PRs    []struct {
		Number int    `json:"number"`
		Branch string `json:"branch"`
		Target string `json:"target"`
		URL    string `json:"url"`
		Title  string `json:"title"`
	} `json:"prs"`
}

// decodeOne decodes stdout, which must hold exactly one JSON value, into v.
func decodeOne(t *testing.T, stdout string, v any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(stdout))
	if err := dec.Decode(v); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON value:\n%s", stdout)
	}
}

func TestGitHubPRStateReportsEachState(t *testing.T) {
	ghRequireTools(t)
	cases := []struct {
		name string
		prs  []map[string]any
		want prStateDoc
	}{
		{"merged", []map[string]any{ghPR(7, "closed", "mill/g1/a", "main", true)},
			prStateDoc{"mill/pr-state@1", 7, "merged", "main", "https://github.example/acme/widgets/pull/7"}},
		{"closed", []map[string]any{ghPR(8, "closed", "mill/g1/a", "release", false)},
			prStateDoc{"mill/pr-state@1", 8, "closed", "release", "https://github.example/acme/widgets/pull/8"}},
		{"open", []map[string]any{ghPR(9, "open", "mill/g1/a", "progress/g1", false)},
			prStateDoc{"mill/pr-state@1", 9, "open", "progress/g1", "https://github.example/acme/widgets/pull/9"}},
		{"none", []map[string]any{ghPR(10, "open", "mill/g1/other", "main", false)},
			prStateDoc{"mill/pr-state@1", 0, "none", "", ""}},
		{"newest wins", []map[string]any{ghPR(3, "closed", "mill/g1/a", "main", false), ghPR(12, "open", "mill/g1/a", "main", false)},
			prStateDoc{"mill/pr-state@1", 12, "open", "main", "https://github.example/acme/widgets/pull/12"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.prs = c.prs })
			res := ghRunHook(t, t.TempDir(), ghQuery(t, "pr-state", map[string]any{"branch": "mill/g1/a"}), ghEnv(s)...)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			var got prStateDoc
			decodeOne(t, res.Stdout, &got)
			if got != c.want {
				t.Fatalf("pr-state = %+v, want %+v", got, c.want)
			}
			gets := s.ghOnly(http.MethodGet)
			if len(gets) != 1 || gets[0].Head != "acme:mill/g1/a" || !strings.Contains(gets[0].Query, "state=all") {
				t.Fatalf("GETs = %+v, want one pulls lookup with head acme:mill/g1/a and state=all", gets)
			}
		})
	}
}

func TestGitHubPRStateEventFromEnvironment(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.prs = []map[string]any{ghPR(5, "open", "mill/g1/a", "main", false)} })
	in := ghQuery(t, "status", map[string]any{"branch": "mill/g1/a"})
	res := ghRunHook(t, t.TempDir(), in, append(ghEnv(s), "MILL_HOOK_EVENT=pr-state")...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	var got prStateDoc
	decodeOne(t, res.Stdout, &got)
	if got.State != "open" || got.Number != 5 {
		t.Fatalf("pr-state = %+v, want open #5", got)
	}
}

func TestGitHubPRListKeepsOpenPRsMatchingPattern(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.prs = []map[string]any{
			ghPR(1, "open", "progress/g66", "main", false),
			ghPR(2, "open", "review/g1/a", "main", false),
			ghPR(3, "closed", "progress/g65", "main", true),
			ghPR(4, "open", "progress/g67", "release", false),
			ghPR(5, "open", "other/progress/g1", "main", false),
		}
	})
	res := ghRunHook(t, t.TempDir(), ghQuery(t, "pr-list", map[string]any{"branch_pattern": "progress/*"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var got prListDoc
	decodeOne(t, res.Stdout, &got)
	if got.Schema != "mill/pr-list@1" {
		t.Fatalf("schema = %q, want mill/pr-list@1", got.Schema)
	}
	if len(got.PRs) != 2 {
		t.Fatalf("prs = %+v, want #1 and #4", got.PRs)
	}
	first, second := got.PRs[0], got.PRs[1]
	if first.Number != 1 || first.Branch != "progress/g66" || first.Target != "main" ||
		first.URL != "https://github.example/acme/widgets/pull/1" || first.Title != "PR 1" {
		t.Fatalf("prs[0] = %+v, want #1 from progress/g66 to main", first)
	}
	if second.Number != 4 || second.Branch != "progress/g67" || second.Target != "release" {
		t.Fatalf("prs[1] = %+v, want #4 from progress/g67 to release", second)
	}
	gets := s.ghOnly(http.MethodGet)
	if len(gets) != 1 || !strings.Contains(gets[0].Query, "state=open") || !strings.Contains(gets[0].Query, "per_page=100") {
		t.Fatalf("GETs = %+v, want one open pulls listing with per_page=100", gets)
	}
}

func TestGitHubPRListPrintsEmptyListWhenNothingMatches(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.prs = []map[string]any{ghPR(2, "open", "review/g1/a", "main", false)} })
	res := ghRunHook(t, t.TempDir(), ghQuery(t, "pr-list", map[string]any{"branch_pattern": "progress/*"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	if got := strings.Join(strings.Fields(res.Stdout), ""); got != `{"schema":"mill/pr-list@1","prs":[]}` {
		t.Fatalf("stdout = %q, want an empty mill/pr-list@1", res.Stdout)
	}
}

func TestGitHubPRStateAndPRListFailOnHTTPError(t *testing.T) {
	ghRequireTools(t)
	for _, in := range []string{
		`{"schema":"mill/forge-query@1","event":"pr-state","remote_url":"git@github.com:acme/widgets.git","branch":"mill/g1/a"}`,
		`{"schema":"mill/forge-query@1","event":"pr-list","remote_url":"git@github.com:acme/widgets.git","branch_pattern":"progress/*"}`,
	} {
		s := ghNewServer(t, "acme", "widgets")
		res := ghRunHook(t, t.TempDir(), in, "MILL_GITHUB_API="+s.srv.URL, "GITHUB_TOKEN=wrong")
		if res.Code == 0 {
			t.Fatalf("exit 0 on HTTP 401 for %s, want non-zero; stdout: %s", in, res.Stdout)
		}
		if !strings.Contains(res.Stderr, "github hook: ") || !strings.Contains(res.Stderr, "401") || !strings.Contains(res.Stderr, "Bad credentials") {
			t.Fatalf("stderr = %q, want a github hook message with the status and the message", res.Stderr)
		}
		if res.Stdout != "" {
			t.Fatalf("stdout = %q after an HTTP error, want nothing", res.Stdout)
		}
	}
}

func TestGitHubHookPublishesWhenMergeOrderStatusRefused(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/parent"] = 41
		s.statusPostStatus = http.StatusForbidden
	})
	in := ghInput(t, map[string]any{
		"review_branch":        "mill/g1/child",
		"base_branch":          "mill/g1/parent",
		"parent_task_id":       "g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first": []map[string]any{
			{"task_id": "g1/parent", "review_branch": "mill/g1/parent", "pr_url": "", "pr_number": 41, "landed": false},
		},
	})
	res := ghRunHook(t, t.TempDir(), in, ghEnv(s)...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/101")
	if posts := ghStatusPosts(s); len(posts) != 1 || posts[0].Path != "/repos/acme/widgets/statuses/"+ghSHA {
		t.Fatalf("status POSTs = %+v, want one to /repos/acme/widgets/statuses/%s", posts, ghSHA)
	}
	for _, want := range []string{"github hook: warning:", "mill/merge-order", ghSHA, "403",
		"Resource not accessible by personal access token", "Commit statuses: Read and write", "acme/widgets"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

func TestGitHubHookCheckWarnsWhenTokenCannotSetStatuses(t *testing.T) {
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusForbidden, "the token cannot set commit statuses (HTTP 403)"},
		{http.StatusNotFound, "the token cannot set commit statuses (HTTP 404)"},
		{http.StatusInternalServerError, "could not confirm the token can set commit statuses (HTTP 500)"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.statusProbeStatus = tc.code })
			res := ghRunCheck(t, s)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0 (a warning only)\nstderr: %s", res.Code, res.Stderr)
			}
			for _, want := range []string{"github hook: warning: " + tc.want, "Commit statuses: Read and write", "acme/widgets"} {
				if !strings.Contains(res.Stderr, want) {
					t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
				}
			}
			if !strings.Contains(res.Stdout, "github hook: ok (acme/widgets; token may create pull requests)") {
				t.Errorf("stdout = %q, want the ok line", res.Stdout)
			}
			if strings.Contains(res.Stdout, "commit statuses") {
				t.Errorf("stdout = %q claims statuses may be set after HTTP %d", res.Stdout, tc.code)
			}
			ghExpectOnlyZeroSHAStatusPost(t, s)
		})
	}
}

func TestGitHubHookCheckConfirmsStatusWrite(t *testing.T) {
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunCheck(t, s)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	if strings.Contains(res.Stderr, "warning") {
		t.Fatalf("stderr = %q, want no warning when the probe answers 422", res.Stderr)
	}
	want := "github hook: ok (acme/widgets; token may create pull requests; token may set commit statuses)"
	if !strings.Contains(res.Stdout, want) {
		t.Fatalf("stdout = %q, want %q", res.Stdout, want)
	}
	ghExpectOnlyZeroSHAStatusPost(t, s)
}

// ghExpectOnlyZeroSHAStatusPost fails unless the check posted exactly one status, the probe to the
// all-zero SHA with the probe context.
func ghExpectOnlyZeroSHAStatusPost(t *testing.T, s *ghServer) {
	t.Helper()
	posts := ghStatusPosts(s)
	if len(posts) != 1 || posts[0].Path != "/repos/acme/widgets/statuses/"+ghZeroSHA {
		t.Fatalf("status POSTs = %+v, want one to the all-zero SHA", posts)
	}
	if b := posts[0].Body; b["state"] != "pending" || b["context"] != "mill/permission-probe" {
		t.Fatalf("probe body = %v, want state pending and context mill/permission-probe", b)
	}
}

// ghFailingJobRun is a failed check run of the GitHub Actions job id.
func ghFailingJobRun(name, job string) map[string]any {
	return map[string]any{"name": name, "status": "completed", "conclusion": "failure",
		"html_url":    "https://github.example/acme/widgets/actions/runs/77/job/" + job,
		"details_url": "https://github.example/acme/widgets/actions/runs/77/job/" + job,
		"output":      map[string]any{"title": "Process completed with exit code 1", "summary": ""}}
}

func TestGhStatusFailingActionsJobCarriesItsLogLines(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	var lines []string
	for i := 1; i <= 100; i++ {
		lines = append(lines, fmt.Sprintf("2026-12-08T10:00:00Z step line %03d", i))
	}
	lines = append(lines, "make: *** [test] Error 1", "FAIL")
	s.ghLocked(func() {
		s.jobLogs = map[string]string{"555": strings.Join(lines, "\n") + "\n"}
		s.checkRuns = []map[string]any{
			{"name": "build", "status": "completed", "conclusion": "success", "html_url": "https://github.example/runs/1",
				"details_url": "https://github.example/acme/widgets/actions/runs/77/job/554"},
			ghFailingJobRun("test", "555"),
		}
	})
	doc := ghRunStatus(t, s)
	if doc.Checks[0].Log != nil {
		t.Fatalf("passing check has a log %q, want none", *doc.Checks[0].Log)
	}
	c := doc.Checks[1]
	if c.State != "failure" || c.Log == nil {
		t.Fatalf("failing check = %+v, want failure with a log", c)
	}
	got := strings.Split(*c.Log, "\n")
	if len(got) != 60 || got[0] != lines[len(lines)-60] || got[59] != "FAIL" {
		t.Fatalf("log has %d lines (first %q), want the last 60 lines of the job log", len(got), got[0])
	}
	if len(*c.Log) > 4096 {
		t.Fatalf("log is %d bytes, want at most 4096", len(*c.Log))
	}
}

func TestGhStatusLongJobLogIsCutOnLineBoundary(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	var lines []string
	for i := 1; i <= 60; i++ {
		lines = append(lines, fmt.Sprintf("%03d %s", i, strings.Repeat("é", 60)))
	}
	s.ghLocked(func() {
		s.jobLogs = map[string]string{"9": strings.Join(lines, "\n")}
		s.checkRuns = []map[string]any{ghFailingJobRun("test", "9")}
	})
	doc := ghRunStatus(t, s)
	c := doc.Checks[0]
	if c.Log == nil {
		t.Fatalf("failing check = %+v, want a log", c)
	}
	if len(*c.Log) > 4096 || !strings.HasSuffix(*c.Log, lines[59]) {
		t.Fatalf("log is %d bytes, want at most 4096 ending with the last line", len(*c.Log))
	}
	for _, l := range strings.Split(*c.Log, "\n") {
		if !slices.Contains(lines, l) {
			t.Fatalf("log line %q is not a whole line of the job log", l)
		}
	}
}

func TestGhStatusLeavesOutMillsOwnStatuses(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		name string
		runs []map[string]any
		want string
	}{
		{"only mill's status is none", nil, "none"},
		{"a running job is pending", []map[string]any{{"name": "test", "status": "in_progress", "conclusion": nil}}, "pending"},
		{"a passed job is success", []map[string]any{{"name": "test", "status": "completed", "conclusion": "success"}}, "success"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() {
				s.statuses = []map[string]any{{"context": "mill/merge-order", "state": "success"}}
				s.checkRuns = tc.runs
			})
			doc := ghRunStatus(t, s)
			if doc.State != tc.want || doc.Checks == nil || len(doc.Checks) != len(tc.runs) {
				t.Fatalf("status = %+v, want state %s with %d checks", doc, tc.want, len(tc.runs))
			}
			if len(doc.Checks) == 1 && doc.Checks[0].Name != "test" {
				t.Fatalf("checks = %+v, want only test", doc.Checks)
			}
		})
	}
}

// failureLogLines is n numbered job log lines that name no failure.
func failureLogLines(what string, n int) []string {
	var lines []string
	for i := 1; i <= n; i++ {
		lines = append(lines, fmt.Sprintf("2026-12-08T10:00:00Z %s %03d", what, i))
	}
	return lines
}

// checkFailureLogs checks which lines of a failed job's log a status hook reports; run gives the
// hook a job log and returns the check's log.
func checkFailureLogs(t *testing.T, run func(t *testing.T, log string) string) {
	t.Helper()
	before, after := failureLogLines("test output", 40), failureLogLines("upload and cleanup", 100)
	first := []string{"2026-12-08T10:00:00Z --- FAIL: TestFirst (0.00s)"}
	second := []string{"2026-12-08T10:00:00Z --- FAIL: TestSecond (0.00s)"}
	errorLine := []string{"2026-12-08T10:00:00Z     first_test.go:12: got 1, want 2"}
	type logCase struct {
		name        string
		lines, want []string
	}
	cases := []logCase{
		{"distant failures are separated", slices.Concat(before, first, after, second, after),
			slices.Concat(before[25:], first, after[:5], []string{"..."}, after[85:], second, after[:5])},
		{"one line between windows is left out", slices.Concat(first, after[:21], second),
			slices.Concat(first, after[:5], []string{"..."}, after[6:21], second)},
		{"adjacent windows are joined", slices.Concat(first, after[:20], second),
			slices.Concat(first, after[:20], second)},
		{"overlapping windows are merged", slices.Concat(before, first, after[:3], second, after),
			slices.Concat(before[25:], first, after[:3], second, after[:5])},
		{"no failure line gives the last 60 lines", after, after[40:]},
	}
	for _, marker := range []string{"--- FAIL: TestFirst (0.00s)", "panic: boom", "FAIL\tacme/widgets\t0.1s", "##[error]exit code 1"} {
		failure := slices.Concat(errorLine, []string{"2026-12-08T10:00:00Z " + marker})
		cases = append(cases, logCase{"cleanup after " + marker, slices.Concat(before, failure, after),
			slices.Concat(before[26:], failure, after[:5])})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, want := run(t, strings.Join(tc.lines, "\n")+"\n"), strings.Join(tc.want, "\n")
			if got != want {
				t.Fatalf("log =\n%s\nwant:\n%s", got, want)
			}
		})
	}
	t.Run("windows over 4096 bytes keep the first", func(t *testing.T) {
		long := failureLogLines(strings.Repeat("é", 60), 50)
		got := run(t, strings.Join(slices.Concat(long, first, long, second, long), "\n"))
		windows := slices.Concat(long[35:], first, long[:5], []string{"..."}, long[35:], second, long[:5])
		if len(got) > 4096 || len(got) < 3900 {
			t.Fatalf("log is %d bytes, want it cut to just under 4096", len(got))
		}
		if !strings.HasPrefix(strings.Join(windows, "\n"), got+"\n") || !strings.Contains(got, first[0]) {
			t.Fatalf("log =\n%s\nwant the first whole lines of the windows", got)
		}
	})
}

func TestGhStatusLogShowsTheLinesAroundEachFailure(t *testing.T) {
	ghRequireTools(t)
	checkFailureLogs(t, func(t *testing.T, log string) string {
		s := ghNewServer(t, "acme", "widgets")
		s.ghLocked(func() {
			s.jobLogs = map[string]string{"555": log}
			s.checkRuns = []map[string]any{ghFailingJobRun("test", "555")}
		})
		doc := ghRunStatus(t, s)
		if len(doc.Checks) != 1 || doc.Checks[0].Log == nil {
			t.Fatalf("checks = %+v, want one with a log", doc.Checks)
		}
		return *doc.Checks[0].Log
	})
}

func TestGhStatusFailedLogFetchKeepsCheckWithoutLog(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.jobLogStatus = http.StatusForbidden
		s.checkRuns = []map[string]any{ghFailingJobRun("test", "555")}
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0 when the log fetch fails\nstderr: %s", res.Code, res.Stderr)
	}
	var doc ghStatusDoc
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, res.Stdout)
	}
	if doc.State != "failure" || len(doc.Checks) != 1 || doc.Checks[0].Log != nil ||
		doc.Checks[0].Summary == "" {
		t.Fatalf("status = %+v, want the failing check with its summary and no log", doc)
	}
	if !strings.Contains(res.Stderr, "could not read the log of job 555") {
		t.Fatalf("stderr = %q, want a warning about the log", res.Stderr)
	}
}

// ghcServe answers the pr-comments endpoints (GET /user, the review and conversation comments of
// a PR, the reactions of a comment) and reports whether r was one of them.
func (s *ghServer) ghcServe(r *http.Request, repoPath string, reply func(int, any)) bool {
	path := r.URL.Path
	if path == "/user" {
		reply(http.StatusOK, map[string]any{"login": s.ghcUser})
		return true
	}
	rest, ok := strings.CutPrefix(path, repoPath+"/")
	if !ok {
		return false
	}
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 3 && (parts[0] == "pulls" || parts[0] == "issues") && parts[2] == "comments":
		var n int
		if _, err := fmt.Sscanf(parts[1], "%d", &n); err != nil {
			return false
		}
		list := s.ghcReview[n]
		if parts[0] == "issues" {
			list = s.ghcIssue[n]
		}
		reply(http.StatusOK, ghcPage(r, list))
		return true
	case len(parts) == 4 && (parts[0] == "pulls" || parts[0] == "issues") && parts[1] == "comments" && parts[3] == "reactions":
		reply(http.StatusOK, ghcPage(r, s.ghcReactions[parts[0]+"/"+parts[2]]))
		return true
	}
	return false
}

// ghcPage returns the page of list that the per_page and page query parameters select.
func ghcPage(r *http.Request, list []map[string]any) []map[string]any {
	per, page := 30, 1
	if v := r.URL.Query().Get("per_page"); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &per); err != nil || per < 1 || per > 100 {
			per = 30
		}
	}
	if v := r.URL.Query().Get("page"); v != "" {
		if _, err := fmt.Sscanf(v, "%d", &page); err != nil || page < 1 {
			page = 1
		}
	}
	start := min((page-1)*per, len(list))
	end := min(start+per, len(list))
	out := list[start:end]
	if out == nil {
		out = []map[string]any{}
	}
	return out
}

// ghcFixtureServer is a fake GitHub API where alice is authenticated and PR 42 holds the
// review and conversation comments of the fixtures.
func ghcFixtureServer(t *testing.T) *ghServer {
	t.Helper()
	s := ghNewServer(t, "acme", "widgets")
	var review, issue []map[string]any
	var reactions map[string][]map[string]any
	embeddedFixture(t, "github", "review.json", &review)
	embeddedFixture(t, "github", "issue.json", &issue)
	embeddedFixture(t, "github", "reactions.json", &reactions)
	s.ghLocked(func() {
		s.ghcUser = "alice"
		s.ghcReview = map[int][]map[string]any{42: review}
		s.ghcIssue = map[int][]map[string]any{42: issue}
		s.ghcReactions = reactions
	})
	return s
}

// ghcComment is one comment of the mill/pr-comments@1 document.
type ghcComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Body      string `json:"body"`
	Confirmed bool   `json:"confirmed"`
}

// ghcDoc is the mill/pr-comments@1 document.
type ghcDoc struct {
	Schema   string        `json:"schema"`
	Comments *[]ghcComment `json:"comments"`
}

// ghcRun runs a pr-comments query with extra fields and decodes the answer.
func ghcRun(t *testing.T, s *ghServer, extra map[string]any) ghcDoc {
	t.Helper()
	res := ghRunHook(t, t.TempDir(), ghQuery(t, "pr-comments", extra), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc ghcDoc
	decodeOne(t, res.Stdout, &doc)
	if doc.Schema != "mill/pr-comments@1" {
		t.Fatalf("schema = %q, want mill/pr-comments@1", doc.Schema)
	}
	if doc.Comments == nil {
		t.Fatalf("comments missing from the answer:\n%s", res.Stdout)
	}
	return doc
}

// ghcByID indexes comments by id.
func ghcByID(comments []ghcComment) map[string]ghcComment {
	out := map[string]ghcComment{}
	for _, c := range comments {
		out[c.ID] = c
	}
	return out
}

func TestGitHubPRCommentsListsReviewAndConversationComments(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	got := ghcRun(t, s, map[string]any{"pr": 42})
	var want ghcDoc
	embeddedFixture(t, "github", "want.json", &want)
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

func TestGitHubPRCommentsPlusOneByMeConfirms(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	byID := ghcByID(*ghcRun(t, s, map[string]any{"pr": 42}).Comments)
	if !byID["review-1005"].Confirmed {
		t.Errorf("review-1005 has a +1 by the authenticated user: want confirmed")
	}
	for _, id := range []string{"review-1003", "issue-2002"} {
		if byID[id].Confirmed {
			t.Errorf("%s has a +1 by someone else only: want unconfirmed", id)
		}
	}
	if byID["issue-2009"].Confirmed {
		t.Errorf("issue-2009 has only a heart by the authenticated user: want unconfirmed")
	}
}

func TestGitHubPRCommentsMillFixReplyConfirmsParentAndIsHidden(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	byID := ghcByID(*ghcRun(t, s, map[string]any{"pr": 42}).Comments)
	// review-1001: review reply; issue-2001: linked URL; issue-2005: bare id; issue-2007: quote.
	for _, id := range []string{"review-1001", "issue-2001", "issue-2005", "issue-2007"} {
		if c, ok := byID[id]; !ok || !c.Confirmed {
			t.Errorf("%s has a /mill fix reply by the authenticated user: want listed and confirmed, got %+v", id, c)
		}
	}
	for _, id := range []string{"review-1002", "issue-2004", "issue-2006", "issue-2008"} {
		if _, ok := byID[id]; ok {
			t.Errorf("%s is a /mill fix marker by the authenticated user: want it left out", id)
		}
	}
	// A /mill fix reply by someone else neither confirms nor hides.
	if c, ok := byID["review-1006"]; !ok || byID["review-1003"].Confirmed {
		t.Errorf("review-1006 is a /mill fix by someone else: want it listed and review-1003 unconfirmed, got %+v", c)
	}
	// A URL that only starts with the comment's URL does not confirm it.
	if byID["issue-2009"].Confirmed {
		t.Errorf("issue-2009 is only linked by a longer URL: want unconfirmed")
	}
}

func TestGitHubPRCommentsListsMyOrdinaryComments(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	byID := ghcByID(*ghcRun(t, s, map[string]any{"pr": 42}).Comments)
	for _, id := range []string{"review-1004", "issue-2003", "issue-2011"} {
		c, ok := byID[id]
		if !ok || c.Author != "alice" {
			t.Errorf("%s is an ordinary comment by the authenticated user: want it listed, got %+v", id, c)
		}
	}
}

func TestGitHubPRCommentsFindsOpenPROfBranch(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	s.ghLocked(func() { s.open["mill/g1/a"] = 42 })
	got := ghcRun(t, s, map[string]any{"branch": "mill/g1/a"})
	var want ghcDoc
	embeddedFixture(t, "github", "want.json", &want)
	if !slices.Equal(*got.Comments, *want.Comments) {
		t.Fatalf("comments:\n got  %+v\n want %+v", *got.Comments, *want.Comments)
	}
}

func TestGitHubPRCommentsBranchWithoutPRPrintsEmptyList(t *testing.T) {
	ghRequireTools(t)
	s := ghcFixtureServer(t)
	res := ghRunHook(t, t.TempDir(), ghQuery(t, "pr-comments", map[string]any{"branch": "mill/g1/none"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	if got := strings.Join(strings.Fields(res.Stdout), ""); got != `{"schema":"mill/pr-comments@1","comments":[]}` {
		t.Fatalf("stdout = %q, want an empty mill/pr-comments@1", res.Stdout)
	}
}

func TestGitHubPRCommentsReadsEveryPage(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	var review, issue []map[string]any
	for i := 1; i <= 101; i++ {
		review = append(review, map[string]any{"id": 5000 + i, "user": map[string]any{"login": "bob"},
			"created_at": fmt.Sprintf("2026-12-01T10:%02d:%02dZ", i/60, i%60), "html_url": fmt.Sprintf("https://github.example/r%d", i),
			"path": "a.go", "line": i, "body": fmt.Sprintf("review %d", i)})
	}
	for i := 1; i <= 101; i++ {
		issue = append(issue, map[string]any{"id": 7000 + i, "user": map[string]any{"login": "carol"},
			"created_at": fmt.Sprintf("2026-12-01T11:%02d:%02dZ", i/60, i%60), "html_url": fmt.Sprintf("https://github.example/i%d", i),
			"body": fmt.Sprintf("issue %d", i)})
	}
	// The +1 by the authenticated user is on the second page of the reactions.
	var reactions []map[string]any
	for range 100 {
		reactions = append(reactions, map[string]any{"content": "+1", "user": map[string]any{"login": "bob"}})
	}
	reactions = append(reactions, map[string]any{"content": "+1", "user": map[string]any{"login": "alice"}})
	s.ghLocked(func() {
		s.ghcUser = "alice"
		s.ghcReview = map[int][]map[string]any{7: review}
		s.ghcIssue = map[int][]map[string]any{7: issue}
		s.ghcReactions = map[string][]map[string]any{"issues/7101": reactions}
	})
	comments := *ghcRun(t, s, map[string]any{"pr": 7}).Comments
	if len(comments) != 202 {
		t.Fatalf("got %d comments, want all 202 (101 review + 101 conversation)", len(comments))
	}
	byID := ghcByID(comments)
	if _, ok := byID["review-5101"]; !ok {
		t.Errorf("review-5101 from the second page is missing")
	}
	if c, ok := byID["issue-7101"]; !ok || !c.Confirmed {
		t.Errorf("issue-7101 from the second page has a +1 by the authenticated user on the second reactions page: want confirmed, got %+v", c)
	}
}

// hmpGhStackedInput is an update of a task stacked on the open review of g1/parent: base_branch is
// the parent's review branch and repo_base_branch the repository's base.
func hmpGhStackedInput(t *testing.T) string {
	t.Helper()
	return ghInput(t, map[string]any{
		"event": "update", "base_branch": "review/g1/parent", "repo_base_branch": "main",
		"parent_task_id": "g1/parent", "parent_review_branch": "review/g1/parent",
		"merge_first": []map[string]any{{"task_id": "g1/parent", "review_branch": "review/g1/parent", "pr_url": "", "pr_number": 7, "landed": false}},
	})
}

func TestGitHubUpdateOpensNoPRWhenNewestWasMergedIntoBase(t *testing.T) {
	ghRequireTools(t)
	plain := ghInput(t, map[string]any{"event": "update"})
	mergeFirst := ghInput(t, map[string]any{"event": "update",
		"merge_first": []map[string]any{{"task_id": "g1/parent", "review_branch": "review/g1/parent", "pr_url": "", "pr_number": 7, "landed": true}}})
	for name, in := range map[string]string{"plain": plain, "merge first": mergeFirst, "stacked": hmpGhStackedInput(t)} {
		s := ghNewServer(t, "acme", "widgets")
		s.prs = []map[string]any{ghPR(5, "closed", "mill/g1/feature", "main", true), ghPR(3, "closed", "mill/g1/feature", "main", false), ghPR(9, "closed", "mill/g1/other", "main", false)}
		res := ghRunHook(t, t.TempDir(), in, ghEnv(s)...)
		ghExpectSuccess(t, res, "pull request #5 of mill/g1/feature was already merged into main; no new pull request opened")
		if strings.Contains(res.Stdout, "://") {
			t.Errorf("%s: stdout = %q, want no URL", name, res.Stdout)
		}
		for _, r := range s.recorded() {
			if r.Method != "GET" {
				t.Errorf("%s: %s %s, want only reads", name, r.Method, r.Path)
			}
		}
	}
}

func TestGitHubUpdateOpensPRWhenNewestWasNotMergedIntoBase(t *testing.T) {
	ghRequireTools(t)
	plain := ghInput(t, map[string]any{"event": "update"})
	for _, c := range []struct {
		name, in, base string
		prs            []map[string]any
	}{
		{"none", plain, "main", nil},
		{"closed unmerged", plain, "main", []map[string]any{ghPR(6, "closed", "mill/g1/feature", "main", false)}},
		{"closed after a merged one", plain, "main", []map[string]any{ghPR(5, "closed", "mill/g1/feature", "main", true), ghPR(6, "closed", "mill/g1/feature", "main", false)}},
		{"merged into another branch", plain, "main", []map[string]any{ghPR(5, "closed", "mill/g1/feature", "review/g1/parent", true)}},
		{"merged into the parent's review branch", hmpGhStackedInput(t), "review/g1/parent", []map[string]any{ghPR(5, "closed", "mill/g1/feature", "review/g1/parent", true)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.prs = c.prs
			res := ghRunHook(t, t.TempDir(), c.in, ghEnv(s)...)
			if res.Code != 0 || !strings.Contains(res.Stdout, "https://") {
				t.Fatalf("exit %d, stdout %q, want the new PR's URL; stderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			if n := s.ghOpen()["mill/g1/feature"]; n == 0 {
				t.Fatalf("no pull request was opened: %+v", s.recorded())
			}
			for _, r := range s.ghOnly("POST") {
				if strings.HasSuffix(r.Path, "/pulls") && r.Body["base"] != c.base {
					t.Errorf("new PR targets %v, want %s", r.Body["base"], c.base)
				}
			}
		})
	}
}

func TestGitHubPublishOpensPRAfterMergedOne(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.prs = []map[string]any{ghPR(5, "closed", "mill/g1/feature", "main", true)}
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), ghEnv(s)...)
	if res.Code != 0 || s.ghOpen()["mill/g1/feature"] == 0 {
		t.Fatalf("exit %d, no PR opened on publish; stdout %q, stderr %q", res.Code, res.Stdout, res.Stderr)
	}
	for _, r := range s.ghOnly("GET") {
		if strings.Contains(r.Query, "state=all") {
			t.Errorf("publish looked up merged pull requests: %s?%s", r.Path, r.Query)
		}
	}
}

func TestGitHubUpdateFailsWhenMergedLookupFails(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.hmpLookupStatus = http.StatusInternalServerError
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "update"}), ghEnv(s)...)
	if res.Code == 0 || res.Stdout != "" || !strings.Contains(res.Stderr, "500") {
		t.Fatalf("exit %d, stdout %q, stderr %q, want the HTTP error", res.Code, res.Stdout, res.Stderr)
	}
	if posts := s.ghOnly("POST"); len(posts) != 0 {
		t.Errorf("posts = %+v, want none", posts)
	}
}

// ghGraphQLPosts returns the GraphQL requests the hook sent.
func ghGraphQLPosts(s *ghServer) []ghRequest {
	var out []ghRequest
	for _, r := range s.ghOnly(http.MethodPost) {
		if r.Path == "/graphql" {
			out = append(out, r)
		}
	}
	return out
}

func TestGitHubHookReadyMarksDraftPRReadyForReview(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/feature"] = 7 })
	in := ghInput(t, map[string]any{"event": "ready"})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/7")
	posts := ghGraphQLPosts(s)
	if len(posts) != 1 {
		t.Fatalf("GraphQL POSTs = %+v, want one", posts)
	}
	query, _ := posts[0].Body["query"].(string)
	if !strings.Contains(query, "markPullRequestReadyForReview") {
		t.Fatalf("GraphQL query = %q, want the markPullRequestReadyForReview mutation", query)
	}
	vars, _ := posts[0].Body["variables"].(map[string]any)
	if vars["id"] != "PR_node7" {
		t.Fatalf("GraphQL variables = %v, want id PR_node7 (the PR's node_id)", posts[0].Body["variables"])
	}
	if len(s.ghOnly(http.MethodPatch)) != 0 || len(ghStatusPosts(s)) != 0 {
		t.Fatalf("requests = %+v, want no PATCH and no status", s.recorded())
	}
}

func TestGitHubHookReadyEventFromEnvironment(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), append(ghEnv(s), "MILL_HOOK_EVENT=ready")...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/7")
	if posts := ghGraphQLPosts(s); len(posts) != 1 {
		t.Fatalf("GraphQL POSTs = %+v, want one", posts)
	}
}

func TestGitHubHookReadyLeavesReadyPRAlone(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.readyPRs = map[int]bool{7: true}
	})
	in := ghInput(t, map[string]any{"event": "ready"})
	ghExpectSuccess(t, ghRunHook(t, t.TempDir(), in, ghEnv(s)...), "https://github.example/acme/widgets/pull/7")
	if posts := ghGraphQLPosts(s); len(posts) != 0 {
		t.Fatalf("GraphQL POSTs = %+v, want none for a PR that is already ready", posts)
	}
	if len(s.ghOnly(http.MethodPatch)) != 0 || len(s.ghOnly(http.MethodPost)) != 0 {
		t.Fatalf("requests = %+v, want no writes", s.recorded())
	}
}

func TestGitHubHookReadyWithoutPRFails(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "ready"}), ghEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure when the branch has no PR\nstdout: %s", res.Stdout)
	}
	for _, want := range []string{"github hook:", "no open pull request", "mill/g1/feature"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
	if posts := ghGraphQLPosts(s); len(posts) != 0 {
		t.Fatalf("GraphQL POSTs = %+v, want none", posts)
	}
}

func TestGitHubHookStalePostsFailedMergeOrderStatus(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "stale"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	posts := ghStatusPosts(s)
	if len(posts) != 1 || posts[0].Path != "/repos/acme/widgets/statuses/"+ghSHA {
		t.Fatalf("status POSTs = %+v, want one to /repos/acme/widgets/statuses/%s", posts, ghSHA)
	}
	if b := posts[0].Body; b["context"] != "mill/merge-order" || b["state"] != "failure" ||
		b["description"] != "stale base: wait for mill to re-publish" {
		t.Fatalf("stale status = %v, want mill/merge-order failure \"stale base: wait for mill to re-publish\"", b)
	}
}

func TestGitHubHookStaleWarnsWhenStatusRefused(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.statusPostStatus = http.StatusForbidden })
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "stale"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0 when GitHub refuses the status\nstderr: %s", res.Code, res.Stderr)
	}
	if posts := ghStatusPosts(s); len(posts) != 1 {
		t.Fatalf("status POSTs = %+v, want one", posts)
	}
	for _, want := range []string{"github hook: warning:", "mill/merge-order", ghSHA, "403", "Commit statuses: Read and write"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

// ghRerunPosts returns the paths of the recorded rerun and rerun-failed-jobs POSTs.
func ghRerunPosts(s *ghServer) []string {
	var out []string
	for _, r := range s.ghOnly(http.MethodPost) {
		if strings.HasSuffix(r.Path, "/rerun-failed-jobs") || strings.HasSuffix(r.Path, "/rerun") {
			out = append(out, r.Path)
		}
	}
	return out
}

func ghRun(id int, sha, conclusion string) map[string]any {
	return map[string]any{"id": id, "head_sha": sha, "status": "completed", "conclusion": conclusion}
}

func TestGitHubHookRerunReRunsOnlyFailedRunsOfHead(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	other := "fedcba9876543210fedcba9876543210fedcba98"
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.workflowRuns = []map[string]any{
			ghRun(11, ghSHA, "failure"),
			ghRun(12, ghSHA, "success"),
			ghRun(13, ghSHA, "failure"),
			ghRun(14, other, "failure"),
		}
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "rerun"}), ghEnv(s)...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/7")
	want := []string{
		"/repos/acme/widgets/actions/runs/11/rerun-failed-jobs",
		"/repos/acme/widgets/actions/runs/13/rerun-failed-jobs",
	}
	if got := ghRerunPosts(s); !slices.Equal(got, want) {
		t.Fatalf("rerun POSTs = %v, want %v", got, want)
	}
}

func TestGitHubHookRerunEventFromEnvironment(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.workflowRuns = []map[string]any{ghRun(11, ghSHA, "failure")}
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, nil), append(ghEnv(s), "MILL_HOOK_EVENT=rerun")...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/7")
	if got := ghRerunPosts(s); len(got) != 1 {
		t.Fatalf("rerun POSTs = %v, want one", got)
	}
}

func TestGitHubHookRerunForbiddenNamesActionsPermission(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.workflowRuns = []map[string]any{ghRun(11, ghSHA, "failure")}
		s.rerunStatus = http.StatusForbidden
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "rerun"}), ghEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure on a 403\nstdout: %s", res.Stdout)
	}
	want := "re-running CI failed: give the token Actions: Read and write on acme/widgets"
	if !strings.Contains(res.Stderr, want) {
		t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
	}
	if strings.TrimSpace(res.Stdout) != "" {
		t.Errorf("stdout = %q, want no PR URL on failure", res.Stdout)
	}
}

func TestGitHubCancelledRunIsReRunWholeAndFailedRunByItsJobs(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.workflowRuns = ghReadRuns(t, "rerun-cancelled")
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "rerun"}), ghEnv(s)...)
	ghExpectSuccess(t, res, "https://github.example/acme/widgets/pull/7")
	want := []string{
		"/repos/acme/widgets/actions/runs/41/rerun",
		"/repos/acme/widgets/actions/runs/43/rerun-failed-jobs",
	}
	if got := ghRerunPosts(s); !slices.Equal(got, want) {
		t.Fatalf("rerun POSTs = %v, want %v", got, want)
	}
}

// ghReadRuns reads testdata/github/<dir>/workflow-runs.json.
func ghReadRuns(t *testing.T, dir string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, "workflow-runs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runs []map[string]any
	if err := json.Unmarshal(data, &runs); err != nil {
		t.Fatalf("decode fixture %s: %v", dir, err)
	}
	return runs
}

// ghReadAnnotations reads testdata/github/<dir>/annotations.json, the annotations of check run id.
func ghReadAnnotations(t *testing.T, dir string, id int) map[int][]map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, "annotations.json"))
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil {
		t.Fatalf("decode fixture %s: %v", dir, err)
	}
	return map[int][]map[string]any{id: list}
}

func TestGitHubStatusMarksCancelledByMissingRunner(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		dir  string
		id   int
		want string
	}{
		{"status-cancelled-no-runner", 21, hook.CancelledNoRunner},
		{"status-cancelled-superseded", 31, ""},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() {
				s.checkRuns = ghStatusFixtureRuns(t, tc.dir)
				s.annotations = ghReadAnnotations(t, tc.dir, tc.id)
			})
			res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
			}
			st, err := hook.ParseStatus([]byte(res.Stdout))
			if err != nil {
				t.Fatalf("ParseStatus: %v\n%s", err, res.Stdout)
			}
			if len(st.Checks) != 1 || st.Checks[0].State != "pending" || st.Checks[0].Cancelled != tc.want {
				t.Fatalf("checks = %+v, want one pending check with cancelled %q", st.Checks, tc.want)
			}
			if st.State != "pending" {
				t.Fatalf("state = %q, want pending", st.State)
			}
			if tc.want == "" && strings.Contains(res.Stdout, "cancelled") {
				t.Fatalf("stdout %s has a cancelled field, want none", res.Stdout)
			}
		})
	}
}

func TestGitHubHookRerunWithoutFailedRunFails(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.workflowRuns = []map[string]any{
			ghRun(12, ghSHA, "success"),
			ghRun(14, "fedcba9876543210fedcba9876543210fedcba98", "failure"),
		}
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "rerun"}), ghEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure when the head has no failed run\nstdout: %s", res.Stdout)
	}
	for _, want := range []string{"github hook:", "no failed or cancelled workflow run", ghSHA} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
	if got := ghRerunPosts(s); len(got) != 0 {
		t.Fatalf("rerun POSTs = %v, want none", got)
	}
}

// ghStatusFixtureRuns reads the check runs of testdata/github/<dir>/check-runs.json.
func ghStatusFixtureRuns(t *testing.T, dir string) []map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, "check-runs.json"))
	if err != nil {
		t.Fatal(err)
	}
	var runs []map[string]any
	if err := json.Unmarshal(data, &runs); err != nil {
		t.Fatalf("decode fixture %s: %v", dir, err)
	}
	return runs
}

func TestGitHubStatusTakesNewestRunOfEachCheck(t *testing.T) {
	ghRequireTools(t)
	failedAfterPass := []map[string]any{
		{"id": 1, "name": "test", "status": "completed", "conclusion": "success", "started_at": "2026-01-01T10:00:00Z"},
		{"id": 2, "name": "test", "status": "completed", "conclusion": "failure", "started_at": "2026-01-01T10:05:00Z"},
	}
	sameStartByID := []map[string]any{
		{"id": 5, "name": "test", "status": "completed", "conclusion": "failure", "started_at": "2026-01-01T10:00:00Z"},
		{"id": 4, "name": "test", "status": "completed", "conclusion": "success", "started_at": "2026-01-01T10:00:00Z"},
	}
	for _, tc := range []struct {
		name string
		runs []map[string]any
		want string
	}{
		{"cancelled then passed", ghStatusFixtureRuns(t, "status-cancelled-then-passed"), "success"},
		{"passed then failed", failedAfterPass, "failure"},
		{"same start time takes the higher id", sameStartByID, "failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.checkRuns = tc.runs })
			doc := ghRunStatus(t, s)
			if doc.State != tc.want {
				t.Fatalf("state = %q, want %q (checks %+v)", doc.State, tc.want, doc.Checks)
			}
			if len(doc.Checks) != 1 {
				t.Fatalf("checks = %+v, want one entry", doc.Checks)
			}
		})
	}
}

func TestGitHubStatusCancelledRunIsPending(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.checkRuns = []map[string]any{
			{"id": 1, "name": "test", "status": "completed", "conclusion": "cancelled", "started_at": "2026-01-01T10:00:00Z"},
		}
	})
	doc := ghRunStatus(t, s)
	if doc.State != "pending" {
		t.Fatalf("state = %q, want pending", doc.State)
	}
	if len(doc.Checks) != 1 || doc.Checks[0].State != "pending" {
		t.Fatalf("checks = %+v, want one pending check", doc.Checks)
	}
}

// ghForgeFixture reads testdata/github/<dir>/pr.json, the GraphQL pullRequest of a PR.
func ghForgeFixture(t *testing.T, dir string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, "pr.json"))
	if err != nil {
		t.Fatal(err)
	}
	var pr map[string]any
	if err := json.Unmarshal(data, &pr); err != nil {
		t.Fatalf("decode fixture %s: %v", dir, err)
	}
	return pr
}

func TestGitHubStatusReportsDraftAndMergeableOfOpenPR(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		dir       string
		draft     bool
		mergeable string
	}{
		{"draft", true, "mergeable"},
		{"ready", false, "mergeable"},
		{"conflicting", false, "conflicting"},
		{"unknown", false, "unknown"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			pr := ghForgeFixture(t, tc.dir)
			s.ghLocked(func() {
				s.open["mill/g1/feature"] = 9
				s.gqlPRs = map[int]map[string]any{9: pr}
			})
			res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			st, err := hook.ParseStatus([]byte(res.Stdout))
			if err != nil {
				t.Fatalf("stdout is not a valid status document: %v\n%s", err, res.Stdout)
			}
			if draft, known := st.DraftKnown(); !known || draft != tc.draft {
				t.Fatalf("draft = %v (known %t), want %v\n%s", draft, known, tc.draft, res.Stdout)
			}
			if st.Mergeable != tc.mergeable {
				t.Fatalf("mergeable = %q, want %q\n%s", st.Mergeable, tc.mergeable, res.Stdout)
			}
		})
	}
}

func TestGitHubStatusWithoutPRLeavesOutDraftAndMergeable(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	st, err := hook.ParseStatus([]byte(res.Stdout))
	if err != nil {
		t.Fatalf("stdout is not a valid status document: %v\n%s", err, res.Stdout)
	}
	if _, known := st.DraftKnown(); known || st.Mergeable != "" {
		t.Fatalf("status = %s, want no draft and no mergeable without an open PR", res.Stdout)
	}
}

// ghRunBaseStatus runs the base-status event and decodes its stdout, which must hold one object.
// It returns the raw object too, to check which keys are present.
func ghRunBaseStatus(t *testing.T, s *ghServer) (ghStatusDoc, map[string]any) {
	t.Helper()
	in := ghInput(t, map[string]any{"event": "base-status", "review_branch": "", "task_id": "", "goal_id": ""})
	res := ghRunHook(t, t.TempDir(), in, ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc ghStatusDoc
	var raw map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, res.Stdout)
	}
	if err := json.Unmarshal([]byte(res.Stdout), &raw); err != nil {
		t.Fatal(err)
	}
	if doc.Schema != "mill/status@1" {
		t.Fatalf("schema = %q, want mill/status@1", doc.Schema)
	}
	for _, r := range s.recorded() {
		if strings.Contains(r.Path, "/pulls") {
			t.Fatalf("request %s %s: base-status must not call the pulls API", r.Method, r.Path)
		}
	}
	return doc, raw
}

func TestBaseStatusFailingActionsCheckReportsLogAndRunURL(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	log, err := os.ReadFile(filepath.Join("testdata", "github", "base-status-failure", "job-901.log"))
	if err != nil {
		t.Fatal(err)
	}
	s.ghLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.jobLogs = map[string]string{"901": string(log)}
		s.checkRuns = ghStatusFixtureRuns(t, "base-status-failure")
	})
	doc, raw := ghRunBaseStatus(t, s)
	if doc.State != "failure" || len(doc.Checks) != 2 {
		t.Fatalf("doc = %+v, want failure with 2 checks", doc)
	}
	if want := "https://github.example/acme/widgets/actions/runs/99"; doc.URL != want {
		t.Fatalf("url = %q, want %q", doc.URL, want)
	}
	for _, k := range []string{"draft", "mergeable"} {
		if _, ok := raw[k]; ok {
			t.Errorf("%s is present, want it left out", k)
		}
	}
	c := doc.Checks[1]
	if c.Name != "test" || c.State != "failure" || c.URL != "https://github.example/acme/widgets/actions/runs/99/job/901" ||
		!strings.Contains(c.Summary, "1 test failed") {
		t.Fatalf("failing check = %+v", c)
	}
	if c.Log == nil || !strings.Contains(*c.Log, "--- FAIL: TestThing") {
		t.Fatalf("log = %v, want the failing lines of the job log", c.Log)
	}
}

func TestBaseStatusSuccessUsesRunURLOfAnyCheck(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.checkRuns = ghStatusFixtureRuns(t, "base-status-success") })
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "success" || len(doc.Checks) != 1 {
		t.Fatalf("doc = %+v, want success with one check", doc)
	}
	if want := "https://github.example/acme/widgets/actions/runs/55"; doc.URL != want {
		t.Fatalf("url = %q, want %q", doc.URL, want)
	}
}

func TestBaseStatusCancelledCheckLaterPassedIsSuccess(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.checkRuns = ghStatusFixtureRuns(t, "base-status-cancelled-then-passed") })
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "success" || len(doc.Checks) != 1 || doc.Checks[0].State != "success" {
		t.Fatalf("doc = %+v, want success with the newest result only", doc)
	}
}

func TestBaseStatusRunningCheckIsPending(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { s.checkRuns = ghStatusFixtureRuns(t, "base-status-pending") })
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "pending" || len(doc.Checks) != 2 {
		t.Fatalf("doc = %+v, want pending with 2 checks", doc)
	}
}

// bgcServe serves testdata/github/base-status-flaky-red; swap makes `check` red and `flaky` green.
func bgcServe(t *testing.T, s *ghServer, swap bool) {
	t.Helper()
	var runs struct {
		WorkflowRuns []map[string]any `json:"workflow_runs"`
	}
	ghStatusFixtureJSON(t, "base-status-flaky-red", "runs.json", &runs)
	checks := ghStatusFixtureRuns(t, "base-status-flaky-red")
	if swap {
		for _, c := range checks {
			if c["name"] == "check" {
				c["conclusion"] = "failure"
			} else {
				c["conclusion"] = "success"
			}
		}
	}
	s.ghLocked(func() {
		s.workflowRuns = runs.WorkflowRuns
		s.checkRuns = checks
		s.jobLogs = map[string]string{"101": "check log\n", "102": "flaky log\n"}
	})
}

// bgcLogFetches counts the job log requests the hook made.
func bgcLogFetches(s *ghServer) int {
	n := 0
	for _, r := range s.recorded() {
		if strings.HasSuffix(r.Path, "/logs") {
			n++
		}
	}
	return n
}

func TestGitHubBaseStatusLeavesOutScheduledWorkflowChecks(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	bgcServe(t, s, false)
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "success" || len(doc.Checks) != 1 || doc.Checks[0].Name != "check" {
		t.Fatalf("doc = %+v, want success with only the check job", doc)
	}
	if n := bgcLogFetches(s); n != 0 {
		t.Fatalf("%d job log fetches, want none", n)
	}
}

func TestGitHubStatusStillCountsScheduledWorkflowChecks(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	bgcServe(t, s, false)
	doc := ghRunStatus(t, s)
	if doc.State != "failure" || len(doc.Checks) != 2 {
		t.Fatalf("doc = %+v, want failure with 2 checks", doc)
	}
}

func TestGitHubBaseStatusFailsOnRedPushCheck(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	bgcServe(t, s, true)
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "failure" || len(doc.Checks) != 1 || doc.Checks[0].Name != "check" {
		t.Fatalf("doc = %+v, want failure from check alone", doc)
	}
}

func TestBaseStatusLeavesOutMillStatuses(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.statuses = []map[string]any{{"context": "mill/merge-order", "state": "failure"}}
	})
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "none" || len(doc.Checks) != 0 || doc.URL != "" {
		t.Fatalf("doc = %+v, want state none without checks", doc)
	}
}

// ghStatusLogFromFixture runs the status hook on the job log testdata/github/<dir>/job.log and
// returns the log of the failing check.
func ghStatusLogFromFixture(t *testing.T, dir string) string {
	t.Helper()
	ghRequireTools(t)
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, "job.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.jobLogs = map[string]string{"555": string(data)}
		s.checkRuns = []map[string]any{ghFailingJobRun("test", "555")}
	})
	doc := ghRunStatus(t, s)
	if len(doc.Checks) != 1 || doc.Checks[0].Log == nil {
		t.Fatalf("checks = %+v, want one with a log", doc.Checks)
	}
	return *doc.Checks[0].Log
}

// checkBlockExcerpt checks the excerpt of a log whose first failing block alone is longer than
// 4096 bytes: at most 4096 bytes cut on a line boundary, the _test.go:N: line and the want and got
// that follow it for each block, and the second block after the start of the first.
func checkBlockExcerpt(t *testing.T, log string) {
	t.Helper()
	if len(log) > 4096 {
		t.Fatalf("log is %d bytes, want at most 4096", len(log))
	}
	if strings.HasSuffix(log, "\n") || strings.HasSuffix(log, "...\n") {
		t.Fatalf("log = %q, want it cut on a line boundary", log)
	}
	first := strings.Index(log, "ci_e2e_test.go:212: keep-watch output differs")
	second := strings.Index(log, "ci_e2e_test.go:301: second: got 1, want 2")
	if first < 0 || second < first {
		t.Fatalf("log =\n%s\nwant the _test.go:N: line of both blocks, the first one first", log)
	}
	for _, want := range []string{"        want: the failure", "        got:  the failure", "diff line 01"} {
		if i := strings.Index(log, want); i < first || i > second {
			t.Fatalf("log =\n%s\nwant %q between the two _test.go:N: lines", log, want)
		}
	}
	if !strings.Contains(log, "\n...\n") {
		t.Fatalf("log =\n%s\nwant ... where the first block is cut", log)
	}
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "TestOk") || strings.Contains(line, "pkg7") {
			t.Fatalf("log =\n%s\nwant passing tests left out, got %q", log, line)
		}
	}
}

func TestGhStatusLogKeepsGotestsumFailBlock(t *testing.T) {
	log := ghStatusLogFromFixture(t, "ci-gotestsum-fail")
	checkBlockExcerpt(t, log)
	for _, want := range []string{
		"=== FAIL: internal/cli TestCIEndToEndKeepWatchSendsAFailureBackAndShowsTheFix (3.21s)\n",
		"=== FAIL: internal/cli TestCIEndToEndSecond (0.10s)\n",
	} {
		if !strings.Contains(log, want) {
			t.Fatalf("log =\n%s\nwant %q", log, want)
		}
	}
}

func TestGhStatusLogKeepsPlainGoTestBlock(t *testing.T) {
	log := ghStatusLogFromFixture(t, "ci-plain-gotest-fail")
	checkBlockExcerpt(t, log)
	if !strings.Contains(log, "Z     ci_e2e_test.go:212:") || strings.Contains(log, "=== RUN") {
		t.Fatalf("log =\n%s\nwant each block to start at its _test.go:N: line, before the RUN line", log)
	}
}

func TestGhStatusLogStripsColourEscapesAndKeepsGotestsumBlock(t *testing.T) {
	log := ghStatusLogFromFixture(t, "ci-gotestsum-colour")
	if strings.Contains(log, "\x1b") {
		t.Fatalf("log = %q, want no ESC byte", log)
	}
	for _, want := range []string{"=== FAIL: internal/cli TestX", "ci_test.go:42:"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log =\n%s\nwant %q", log, want)
		}
	}
	tests, named := cistatus.FailingTests(log)
	if !named || !slices.Contains(tests, cistatus.FailedTest{Pkg: "internal/cli", Name: "TestX"}) {
		t.Fatalf("FailingTests = %v, %v, want TestX in internal/cli", tests, named)
	}
}

// ghStatusFixtureJSON decodes testdata/github/<dir>/<name> into v.
func ghStatusFixtureJSON(t *testing.T, dir, name string, v any) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "github", dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, v); err != nil {
		t.Fatalf("decode fixture %s/%s: %v", dir, name, err)
	}
}

// ghWorkflowFileIssue serves the workflow-file-issue testdata: a failed run without check runs
// or jobs.
func ghWorkflowFileIssue(t *testing.T, s *ghServer) {
	t.Helper()
	var runs struct {
		WorkflowRuns []map[string]any `json:"workflow_runs"`
	}
	var checkRuns struct {
		CheckRuns []map[string]any `json:"check_runs"`
	}
	var jobs map[string]any
	ghStatusFixtureJSON(t, "workflow-file-issue", "runs.json", &runs)
	ghStatusFixtureJSON(t, "workflow-file-issue", "check-runs.json", &checkRuns)
	ghStatusFixtureJSON(t, "workflow-file-issue", "jobs.json", &jobs)
	s.ghLocked(func() {
		s.workflowRuns = runs.WorkflowRuns
		s.checkRuns = checkRuns.CheckRuns
		s.runJobs = map[int]map[string]any{77: jobs}
	})
}

func TestGitHubStatusReportsWorkflowRunWithoutJobAsFailure(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	ghWorkflowFileIssue(t, s)
	doc := ghRunStatus(t, s)
	if doc.State != "failure" {
		t.Fatalf("state = %q, want failure (checks %+v)", doc.State, doc.Checks)
	}
	if len(doc.Checks) != 1 || doc.Checks[0].Name != ".github/workflows/check.yml" {
		t.Fatalf("checks = %+v, want one check named .github/workflows/check.yml", doc.Checks)
	}
	c := doc.Checks[0]
	if c.State != "failure" || c.URL != "https://github.example/acme/widgets/actions/runs/77" {
		t.Fatalf("check = %+v, want failure with the run's html_url", c)
	}
	for _, want := range []string{"failed without any job", ".github/workflows/check.yml", "actionlint"} {
		if !strings.Contains(c.Summary, want) {
			t.Fatalf("summary = %q, want it to contain %q", c.Summary, want)
		}
	}
}

func TestGitHubBaseStatusReportsWorkflowRunWithoutJobAsFailure(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	ghWorkflowFileIssue(t, s)
	doc, _ := ghRunBaseStatus(t, s)
	if doc.State != "failure" {
		t.Fatalf("state = %q, want failure (checks %+v)", doc.State, doc.Checks)
	}
	if len(doc.Checks) != 1 || doc.Checks[0].Name != ".github/workflows/check.yml" {
		t.Fatalf("checks = %+v, want one check named .github/workflows/check.yml", doc.Checks)
	}
	c := doc.Checks[0]
	if !strings.Contains(c.Summary, "failed without any job") || c.URL != "https://github.example/acme/widgets/actions/runs/77" {
		t.Fatalf("checks = %+v, want the workflow file issue check with its run url and summary", doc.Checks)
	}
}

func TestGitHubStatusWorkflowRunsThatAreNotFileIssuesAddNoCheck(t *testing.T) {
	ghRequireTools(t)
	run := func(id int, status, conclusion string) map[string]any {
		return map[string]any{"id": id, "head_sha": ghSHA, "status": status, "conclusion": conclusion,
			"path": ".github/workflows/ci.yml", "html_url": fmt.Sprintf("https://github.example/acme/widgets/actions/runs/%d", id)}
	}
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.checkRuns = []map[string]any{
			{"id": 1, "name": "test", "status": "completed", "conclusion": "failure", "started_at": "2026-01-01T10:00:00Z",
				"html_url": "https://github.example/acme/widgets/actions/runs/10/job/5", "details_url": "https://github.example/acme/widgets/actions/runs/10/job/5"},
		}
		s.workflowRuns = []map[string]any{
			run(10, "completed", "failure"), // has a job: reported through its check run
			run(11, "completed", "success"),
			run(12, "in_progress", ""),
			run(13, "completed", "failure"), // no check run, but the jobs list has a job
		}
		s.runJobs = map[int]map[string]any{13: {"total_count": 1, "jobs": []map[string]any{{"id": 6}}}}
	})
	doc := ghRunStatus(t, s)
	if len(doc.Checks) != 1 || doc.Checks[0].Name != "test" || doc.State != "failure" {
		t.Fatalf("state %q checks = %+v, want only the test check", doc.State, doc.Checks)
	}
}

// kflLog runs the status hook on a job log and returns the log of the failing check.
func kflLog(t *testing.T, data string) string {
	t.Helper()
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.jobLogs = map[string]string{"555": data}
		s.checkRuns = []map[string]any{ghFailingJobRun("test", "555")}
	})
	doc := ghRunStatus(t, s)
	if len(doc.Checks) != 1 || doc.Checks[0].Log == nil {
		t.Fatalf("checks = %+v, want one with a log", doc.Checks)
	}
	return *doc.Checks[0].Log
}

func TestGhStatusLogKeepsFailLineOfLongPlainBlock(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "github", "ci-plain-gotest-long", "job.log"))
	if err != nil {
		t.Fatal(err)
	}
	log := kflLog(t, string(data))
	if len(log) > 4096 {
		t.Fatalf("log is %d bytes, want at most 4096", len(log))
	}
	if !strings.Contains(log, "long_test.go:88:") || !strings.Contains(log, "\n...\n") ||
		!strings.Contains(log, "--- FAIL: TestY (4.20s)") {
		t.Fatalf("log =\n%s\nwant the _test.go:N: line, a ... line and the --- FAIL: TestY line", log)
	}
	tests, named := cistatus.FailingTests(log)
	if !named || !slices.ContainsFunc(tests, func(f cistatus.FailedTest) bool { return f.Name == "TestY" }) {
		t.Fatalf("FailingTests = %v, %v, want TestY", tests, named)
	}
}

func TestGhStatusLogKeepsFailLineOfEveryLongPlainBlock(t *testing.T) {
	var b strings.Builder
	for _, name := range []string{"TestA", "TestB"} {
		fmt.Fprintf(&b, "2026-12-08T10:00:00.1234567Z === RUN   %s\n", name)
		fmt.Fprintf(&b, "2026-12-08T10:00:00.1234567Z     %s_test.go:10: first check failed\n", name)
		for i := 0; i < 200; i++ {
			fmt.Fprintf(&b, "2026-12-08T10:00:00.1234567Z     %s_test.go:%d: step %03d of the replay of the request\n", name, 20+i, i)
		}
		fmt.Fprintf(&b, "2026-12-08T10:00:00.1234567Z --- FAIL: %s (1.00s)\n", name)
	}
	b.WriteString("2026-12-08T10:00:00.1234567Z FAIL\n")
	log := kflLog(t, b.String())
	if len(log) > 4096 {
		t.Fatalf("log is %d bytes, want at most 4096", len(log))
	}
	for _, want := range []string{"--- FAIL: TestA (1.00s)", "--- FAIL: TestB (1.00s)", "TestA_test.go:10:", "TestB_test.go:10:"} {
		if !strings.Contains(log, want) {
			t.Fatalf("log =\n%s\nwant %q", log, want)
		}
	}
}

// ghCancelledUnexpandedMatrix serves the status-cancelled-unexpanded-matrix testdata: an older
// workflow run with cancelled unexpanded check and scope jobs, a newer one with green legs.
func ghCancelledUnexpandedMatrix(t *testing.T, s *ghServer) {
	t.Helper()
	var runs struct {
		WorkflowRuns []map[string]any `json:"workflow_runs"`
	}
	var checkRuns struct {
		CheckRuns []map[string]any `json:"check_runs"`
	}
	ghStatusFixtureJSON(t, "status-cancelled-unexpanded-matrix", "workflow-runs.json", &runs)
	ghStatusFixtureJSON(t, "status-cancelled-unexpanded-matrix", "check-runs.json", &checkRuns)
	s.ghLocked(func() {
		s.workflowRuns = runs.WorkflowRuns
		s.checkRuns = checkRuns.CheckRuns
	})
}

// ghCheckNames lists the names of the checks of doc.
func ghCheckNames(doc ghStatusDoc) []string {
	var names []string
	for _, c := range doc.Checks {
		names = append(names, c.Name)
	}
	return names
}

// ghCancelledRun is a cancelled check run of check suite suite.
func ghCancelledRun(id int, name string, suite int) map[string]any {
	return map[string]any{"id": id, "name": name, "status": "completed", "conclusion": "cancelled",
		"started_at": "2026-12-01T10:00:05Z", "check_suite": map[string]any{"id": suite}}
}

// ghGreenRun is a successful check run of check suite suite.
func ghGreenRun(id int, name string, suite int) map[string]any {
	return map[string]any{"id": id, "name": name, "status": "completed", "conclusion": "success",
		"started_at": "2026-12-01T10:01:05Z", "check_suite": map[string]any{"id": suite}}
}

// ghWorkflowRun is a workflow run of workflow wf for the head SHA, owning check suite suite.
func ghWorkflowRun(id, wf, suite int, created string) map[string]any {
	return map[string]any{"id": id, "workflow_id": wf, "check_suite_id": suite, "head_sha": ghSHA,
		"event": "pull_request", "status": "completed", "conclusion": "success", "created_at": created}
}

// ghWantCancelledRun fails unless doc is pending and has exactly one check of the workflow path,
// pending, linking to url and marked with mark.
func ghWantCancelledRun(t *testing.T, doc hook.Status, path, url, mark string) {
	t.Helper()
	var got []hook.StatusCheck
	for _, c := range doc.Checks {
		if c.Name == path {
			got = append(got, c)
		}
	}
	if doc.State != "pending" || len(got) != 1 || got[0].State != "pending" || got[0].URL != url || got[0].Cancelled != mark {
		t.Fatalf("state = %q, checks = %+v, want pending with one check %s (url %s, cancelled %q)", doc.State, doc.Checks, path, url, mark)
	}
}

// ghParsedStatus runs the status event, with extra fields in its input, and parses the answer.
func ghParsedStatus(t *testing.T, s *ghServer, event string, extra map[string]any) hook.Status {
	t.Helper()
	input := map[string]any{"event": event}
	for k, v := range extra {
		input[k] = v
	}
	res := ghRunHook(t, t.TempDir(), ghInput(t, input), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	st, err := hook.ParseStatus([]byte(res.Stdout))
	if err != nil {
		t.Fatalf("ParseStatus: %v\n%s", err, res.Stdout)
	}
	return st
}

const (
	ghCIPath = ".github/workflows/ci.yml"
	ghCIRun  = "https://github.example/acme/widgets/actions/runs/700"
)

func TestGitHubCancelledRunWithNewerGreenRunIsOneMarkedCheck(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	ghCancelledUnexpandedMatrix(t, s)
	doc := ghParsedStatus(t, s, "status", nil)
	ghWantCancelledRun(t, doc, ghCIPath, ghCIRun, hook.CancelledRun)
	var names []string
	for _, c := range doc.Checks {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	if want := []string{ghCIPath, "check (macos-latest)", "check (ubuntu-latest)", "scope"}; !slices.Equal(names, want) {
		t.Fatalf("checks = %v, want %v", names, want)
	}
}

// ghCancelledAndGreen serves a cancelled run 700 of the ci workflow, whose lint job was
// cancelled, and a newer green run 701 of it. The jobs match their run by check suite.
func ghCancelledAndGreen(s *ghServer) {
	old := ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z")
	old["conclusion"], old["path"], old["html_url"] = "cancelled", ghCIPath, ghCIRun
	s.checkRuns = []map[string]any{ghCancelledRun(21, "lint", 500), ghGreenRun(2, "test", 501)}
	s.workflowRuns = []map[string]any{old, ghWorkflowRun(701, 42, 501, "2026-12-01T10:01:00Z")}
}

func TestGitHubCancelledRunIsUnmarkedWhileAnotherRunIsActive(t *testing.T) {
	ghRequireTools(t)
	for _, status := range []string{"queued", "in_progress"} {
		t.Run(status, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() {
				ghCancelledAndGreen(s)
				s.workflowRuns[1]["status"] = status
				delete(s.workflowRuns[1], "conclusion")
			})
			doc := ghParsedStatus(t, s, "status", nil)
			ghWantCancelledRun(t, doc, ghCIPath, ghCIRun, "")
			if len(doc.Checks) != 2 {
				t.Fatalf("checks = %+v, want test and the workflow", doc.Checks)
			}
		})
	}
}

func TestGitHubCancelledRunReRunToSuccessLeavesNoMark(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() { ghCancelledAndGreen(s) })
	ghWantCancelledRun(t, ghParsedStatus(t, s, "status", nil), ghCIPath, ghCIRun, hook.CancelledRun)
	s.ghLocked(func() {
		s.workflowRuns[0]["conclusion"] = "success"
		s.checkRuns = []map[string]any{ghGreenRun(22, "lint", 500), ghGreenRun(2, "test", 501)}
	})
	doc := ghParsedStatus(t, s, "status", nil)
	if doc.State != "success" || len(doc.Checks) != 2 {
		t.Fatalf("state = %q, checks = %+v, want success of lint and test", doc.State, doc.Checks)
	}
	for _, c := range doc.Checks {
		if c.Cancelled != "" {
			t.Fatalf("check %+v, want no mark", c)
		}
	}
}

func TestGitHubCancelledRunWithoutRunnerStaysNoRunner(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		ghCancelledAndGreen(s)
		s.annotations = ghReadAnnotations(t, "status-cancelled-no-runner", 21)
	})
	doc := ghParsedStatus(t, s, "status", nil)
	ghWantCancelledRun(t, doc, "lint", "", hook.CancelledNoRunner)
	if len(doc.Checks) != 2 {
		t.Fatalf("checks = %+v, want only lint and test", doc.Checks)
	}
}

func TestGitHubCancelledRunIsNotReportedForBaseStatusOrCIProbe(t *testing.T) {
	ghRequireTools(t)
	for _, tc := range []struct {
		name, event string
		extra       map[string]any
	}{
		{"base-status", "base-status", nil},
		{"ci probe", "status", map[string]any{"ci_probe": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { ghCancelledAndGreen(s) })
			doc := ghParsedStatus(t, s, tc.event, tc.extra)
			if doc.State != "success" || len(doc.Checks) != 1 || doc.Checks[0].Name != "test" {
				t.Fatalf("state = %q, checks = %+v, want success of test only", doc.State, doc.Checks)
			}
		})
	}
}

func TestGitHubCancelledRunMatchedByDetailsURLListsNewestRunOfTheWorkflow(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		var runs, checks []map[string]any
		for i, id := range []int{700, 701} {
			run := ghWorkflowRun(id, 42, 500+i, fmt.Sprintf("2026-12-01T10:0%d:00Z", i))
			run["conclusion"], run["path"] = "cancelled", ghCIPath
			run["html_url"] = fmt.Sprintf("https://github.example/acme/widgets/actions/runs/%d", id)
			runs = append(runs, run)
			check := ghCancelledRun(1+i, fmt.Sprintf("lint %d", i), 900)
			check["details_url"] = fmt.Sprintf("https://github.example/acme/widgets/actions/runs/%d/job/%d", id, 1+i)
			checks = append(checks, check)
		}
		s.workflowRuns, s.checkRuns = runs, checks
	})
	doc := ghParsedStatus(t, s, "status", nil)
	ghWantCancelledRun(t, doc, ghCIPath, "https://github.example/acme/widgets/actions/runs/701", hook.CancelledRun)
	if len(doc.Checks) != 1 {
		t.Fatalf("checks = %+v, want the workflow only", doc.Checks)
	}
}

func TestGhStatusCancelledRunReplacedByMatrixLegsIsDroppedWithoutNewerRun(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.checkRuns = []map[string]any{
			ghCancelledRun(1, "check", 500),
			ghGreenRun(2, "check (ubuntu-latest)", 500),
			ghGreenRun(3, "check (macos-latest)", 500),
		}
		s.workflowRuns = []map[string]any{ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z")}
	})
	doc := ghRunStatus(t, s)
	if doc.State != "success" {
		t.Fatalf("state = %q, want success (checks %+v)", doc.State, doc.Checks)
	}
	if names := ghCheckNames(doc); slices.Contains(names, "check") || len(names) != 2 {
		t.Fatalf("checks = %v, want only the two matrix legs", names)
	}
}

func TestGhStatusCancelledRunNeitherSupersededNorReplacedStaysPending(t *testing.T) {
	ghRequireTools(t)
	legRunning := ghGreenRun(2, "check (ubuntu-latest)", 500)
	legRunning["status"] = "in_progress"
	delete(legRunning, "conclusion")
	for _, tc := range []struct {
		name   string
		checks []map[string]any
		wfruns []map[string]any
	}{
		{"newer run of another workflow",
			[]map[string]any{ghCancelledRun(1, "lint", 500), ghGreenRun(2, "test", 501)},
			[]map[string]any{ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z"), ghWorkflowRun(701, 43, 501, "2026-12-01T10:01:00Z")}},
		{"own run is the newest",
			[]map[string]any{ghCancelledRun(1, "lint", 501), ghGreenRun(2, "test", 500)},
			[]map[string]any{ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z"), ghWorkflowRun(701, 42, 501, "2026-12-01T10:01:00Z")}},
		{"no workflow run listed",
			[]map[string]any{ghCancelledRun(1, "lint", 500), ghGreenRun(2, "test", 501)},
			nil},
		{"matrix legs not completed",
			[]map[string]any{ghCancelledRun(1, "check", 500), legRunning},
			[]map[string]any{ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z")}},
		{"other check with a similar name",
			[]map[string]any{ghCancelledRun(1, "check", 500), ghGreenRun(2, "checker (ubuntu-latest)", 500)},
			[]map[string]any{ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := ghNewServer(t, "acme", "widgets")
			s.ghLocked(func() { s.checkRuns, s.workflowRuns = tc.checks, tc.wfruns })
			doc := ghRunStatus(t, s)
			if doc.State != "pending" {
				t.Fatalf("state = %q, want pending (checks %+v)", doc.State, doc.Checks)
			}
			if len(doc.Checks) != 2 {
				t.Fatalf("checks = %v, want both checks listed", ghCheckNames(doc))
			}
		})
	}
}

func TestGhStatusFailedWorkflowRunsLookupNeverReportsSuccess(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	ghCancelledUnexpandedMatrix(t, s)
	s.ghLocked(func() { s.workflowRunsStatus = http.StatusInternalServerError })
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure when the workflow runs cannot be listed\nstdout: %s", res.Stdout)
	}
	if strings.Contains(res.Stdout, "success") {
		t.Fatalf("stdout = %s, want no success", res.Stdout)
	}
	for _, want := range []string{"github hook:", "/actions/runs", "HTTP 500"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

func TestGhStatusSupersededCancelledRunWithoutRunnerIsStillReported(t *testing.T) {
	ghRequireTools(t)
	s := ghNewServer(t, "acme", "widgets")
	s.ghLocked(func() {
		s.checkRuns = []map[string]any{ghCancelledRun(21, "lint", 500), ghGreenRun(2, "test", 501)}
		s.workflowRuns = []map[string]any{
			ghWorkflowRun(700, 42, 500, "2026-12-01T10:00:00Z"),
			ghWorkflowRun(701, 42, 501, "2026-12-01T10:01:00Z"),
		}
		s.annotations = ghReadAnnotations(t, "status-cancelled-no-runner", 21)
	})
	res := ghRunHook(t, t.TempDir(), ghInput(t, map[string]any{"event": "status"}), ghEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	st, err := hook.ParseStatus([]byte(res.Stdout))
	if err != nil {
		t.Fatalf("ParseStatus: %v\n%s", err, res.Stdout)
	}
	if st.State != "pending" {
		t.Fatalf("state = %q, want pending", st.State)
	}
	found := false
	for _, c := range st.Checks {
		if c.Name == "lint" {
			found = c.State == "pending" && c.Cancelled == hook.CancelledNoRunner
		}
	}
	if !found {
		t.Fatalf("checks = %+v, want lint pending with cancelled %q", st.Checks, hook.CancelledNoRunner)
	}
}
