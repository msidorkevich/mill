package hooks_test

import (
	"bytes"
	"encoding/base64"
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
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/testenv"
)

const bbScript = "bitbucket/pr.sh"

// bbRequest is one request the fake Bitbucket API received.
type bbRequest struct {
	Method   string
	Path     string
	RawQuery string
	Q        string // the decoded q query parameter, for pull request lookups
	Auth     string
	Body     map[string]any
}

// bbServer is a fake Bitbucket Cloud REST 2.0 API for one repository.
type bbServer struct {
	// hmpLookupStatus, when set, answers the lookup of PRs by state with this code.
	hmpLookupStatus int

	t         *testing.T
	workspace string
	repo      string
	srv       *httptest.Server

	mu       sync.Mutex
	wantAuth string
	open     map[string]int // review branch -> open PR id
	noRepo   bool           // GET /repositories/{ws}/{repo} answers 404
	requests []bbRequest
	// statuses holds the build statuses of each commit or branch, served pageSize at a time.
	statuses map[string][]map[string]any
	pageSize int
	// prDetail and diffstat hold the body of GET pullrequests/{id} and the values of its diffstat,
	// by PR id; a PR without an entry answers a plain PR with an empty diffstat.
	prDetail map[int]map[string]any
	diffstat map[int][]map[string]any
	// probeStatus answers the empty POST pullrequests permission probe (default 400).
	probeStatus int
	// statusesStatus, when set, answers every GET of commit statuses with this error status.
	statusesStatus int
	// buildStatusStatus, when set, answers every build status POST with this error status.
	buildStatusStatus int
	// statusProbeStatus answers the empty {} build status POST permission probe (default 400).
	statusProbeStatus int
	// tasksStatus, when set for a method, answers every task call with that method with this
	// error status.
	tasksStatus map[string]int
	// tasks holds the tasks of each pull request, served pageSize at a time.
	tasks    map[int][]map[string]any
	nextTask int
	// prs are full pull request objects (any state) served to listings that name a state.
	prs []map[string]any
	// pipelines holds the pipelines by build number.
	pipelines map[string]bbPipeline
	// bbcUser answers GET /user; bbcComments holds the comments of each pull request, served
	// pageSize at a time.
	bbcUser     map[string]any
	bbcComments map[int][]map[string]any
	// pipelineRunStatus, when set, answers each POST pipelines/ with this error status.
	pipelineRunStatus int
}

// bbPipeline is a pipeline of the fake API: its uuid, its steps and the log of each step uuid.
// A step without a log answers 404.
type bbPipeline struct {
	uuid  string
	steps []map[string]any
	logs  map[string]string
}

func bbNewServer(t *testing.T, workspace, repo string) *bbServer {
	t.Helper()
	s := &bbServer{t: t, workspace: workspace, repo: repo, open: map[string]int{}, statuses: map[string][]map[string]any{}, tasks: map[int][]map[string]any{}, tasksStatus: map[string]int{}, wantAuth: "Bearer test-token"}
	s.srv = httptest.NewServer(http.HandlerFunc(s.handle))
	t.Cleanup(s.srv.Close)
	return s
}

var bbTasksPattern = regexp.MustCompile(`^(.*)/(\d+)/tasks(?:/(\d+))?$`)

var bbQueryPattern = regexp.MustCompile(`^source\.branch\.name="([^"]+)" AND state="OPEN"$`)

var bbBranchQueryPattern = regexp.MustCompile(`^source\.branch\.name="([^"]+)"$`)

func (s *bbServer) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := bbRequest{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Q:        r.URL.Query().Get("q"),
		Auth:     r.Header.Get("Authorization"),
	}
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
	fail := func(status int, msg string) {
		reply(status, map[string]any{"type": "error", "error": map[string]string{"message": msg}})
	}
	if req.Auth != s.wantAuth {
		fail(http.StatusUnauthorized, "Token is invalid or not supported for this endpoint.")
		return
	}
	repoPath := "/repositories/" + s.workspace + "/" + s.repo
	pullsPath := repoPath + "/pullrequests"
	pr := func(id int) map[string]any {
		return map[string]any{
			"id":    id,
			"links": map[string]any{"html": map[string]string{"href": s.html(id)}},
		}
	}
	// page serves all pageSize values at a time, with a next link while more remain.
	page := func(all []map[string]any) {
		n := 1
		if p := r.URL.Query().Get("page"); p != "" {
			if _, err := fmt.Sscanf(p, "%d", &n); err != nil {
				fail(http.StatusBadRequest, "bad page "+p)
				return
			}
		}
		size := s.pageSize
		if size == 0 {
			size = len(all) + 1
		}
		lo, hi := min((n-1)*size, len(all)), min(n*size, len(all))
		body := map[string]any{"values": append([]map[string]any{}, all[lo:hi]...), "page": n, "pagelen": size}
		if hi < len(all) {
			// Like Bitbucket, the next link keeps the request's other query parameters.
			q := r.URL.Query()
			q.Set("page", fmt.Sprint(n+1))
			body["next"] = fmt.Sprintf("%s%s?%s", s.srv.URL, r.URL.Path, q.Encode())
		}
		reply(http.StatusOK, body)
	}
	// prID and taskID name a pull request's tasks (…/pullrequests/{id}/tasks[/{task}]).
	var prID, taskID int
	isTasks := false
	if m := bbTasksPattern.FindStringSubmatch(r.URL.Path); m != nil && m[1] == pullsPath {
		isTasks = true
		fmt.Sscanf(m[2], "%d", &prID)
		if m[3] != "" {
			fmt.Sscanf(m[3], "%d", &taskID)
		}
	}
	switch {
	case r.Method == http.MethodPost && r.URL.Path == repoPath+"/pipelines/":
		if s.pipelineRunStatus != 0 {
			fail(s.pipelineRunStatus, "Pipelines is not enabled for this repository")
			return
		}
		reply(http.StatusCreated, map[string]any{"type": "pipeline", "uuid": "{run-1}", "build_number": 42})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/pipelines/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, repoPath+"/pipelines/"), "/")
		var p *bbPipeline
		for build, cand := range s.pipelines {
			if parts[0] == build || parts[0] == cand.uuid {
				p = &cand
			}
		}
		switch {
		case p == nil:
			fail(http.StatusNotFound, "Not Found")
		case len(parts) == 1:
			reply(http.StatusOK, map[string]any{"uuid": p.uuid})
		case len(parts) == 3 && parts[1] == "steps" && parts[2] == "":
			reply(http.StatusOK, map[string]any{"values": p.steps})
		case len(parts) == 4 && parts[1] == "steps" && parts[3] == "log":
			log, ok := p.logs[parts[2]]
			if !ok {
				fail(http.StatusNotFound, "Not Found")
				return
			}
			w.Header().Set("Content-Type", "text/plain")
			if _, err := io.WriteString(w, log); err != nil {
				s.t.Errorf("write log: %v", err)
			}
		default:
			fail(http.StatusNotFound, "Not Found")
		}
	case isTasks:
		if code := s.tasksStatus[r.Method]; code != 0 {
			fail(code, "Your credentials lack one or more required privilege scopes.")
			return
		}
		switch {
		case r.Method == http.MethodGet && taskID == 0:
			page(s.tasks[prID])
		case r.Method == http.MethodPost && taskID == 0:
			s.nextTask++
			task := map[string]any{"id": s.nextTask, "content": req.Body["content"], "state": "UNRESOLVED"}
			s.tasks[prID] = append(s.tasks[prID], task)
			reply(http.StatusCreated, task)
		case r.Method == http.MethodPut && taskID != 0:
			for _, task := range s.tasks[prID] {
				if task["id"] == taskID {
					if st, ok := req.Body["state"].(string); ok {
						task["state"] = st
					}
					reply(http.StatusOK, task)
					return
				}
			}
			fail(http.StatusNotFound, "task not found")
		default:
			fail(http.StatusNotFound, "Not Found")
		}
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, repoPath+"/commit/") &&
		strings.HasSuffix(r.URL.Path, "/statuses/build"):
		if len(req.Body) == 0 {
			// Like Bitbucket: an empty status lacks its required fields.
			status := s.statusProbeStatus
			if status == 0 {
				status = http.StatusBadRequest
			}
			fail(status, "state: This field is required.")
			return
		}
		if s.buildStatusStatus != 0 {
			fail(s.buildStatusStatus, "Your credentials lack one or more required privilege scopes.")
			return
		}
		reply(http.StatusCreated, req.Body)
	case r.Method == http.MethodGet && r.URL.Path == repoPath:
		if s.noRepo {
			fail(http.StatusNotFound, "Repository not found")
			return
		}
		reply(http.StatusOK, map[string]any{
			"full_name":  s.workspace + "/" + s.repo,
			"mainbranch": map[string]string{"name": "main"},
		})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, repoPath+"/commit/") &&
		strings.HasSuffix(r.URL.Path, "/statuses"):
		if s.statusesStatus != 0 {
			fail(s.statusesStatus, "Access denied")
			return
		}
		ref := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, repoPath+"/commit/"), "/statuses")
		page(s.statuses[ref])
	case r.Method == http.MethodGet && r.URL.Path == pullsPath && r.URL.Query().Has("state"):
		if s.hmpLookupStatus != 0 {
			fail(s.hmpLookupStatus, "lookup failed")
			return
		}
		// Like Bitbucket: only the listed states, optionally of one source branch.
		branch := ""
		if req.Q != "" {
			m := bbBranchQueryPattern.FindStringSubmatch(req.Q)
			if m == nil {
				fail(http.StatusBadRequest, "unexpected q: "+req.Q)
				return
			}
			branch = m[1]
		}
		var values []map[string]any
		for _, pr := range s.prs {
			if slices.Contains(r.URL.Query()["state"], pr["state"].(string)) &&
				(branch == "" || bbDig(pr, "source", "branch", "name") == branch) {
				values = append(values, pr)
			}
		}
		page(values)
	case r.Method == http.MethodGet && r.URL.Path == pullsPath:
		m := bbQueryPattern.FindStringSubmatch(req.Q)
		if m == nil {
			fail(http.StatusBadRequest, "unexpected q: "+req.Q)
			return
		}
		values := []map[string]any{}
		if id, ok := s.open[m[1]]; ok {
			values = append(values, pr(id))
		}
		reply(http.StatusOK, map[string]any{"values": values, "pagelen": 10, "page": 1})
	case r.Method == http.MethodPost && r.URL.Path == pullsPath:
		id := 100 + len(s.open)
		src, _ := req.Body["source"].(map[string]any)
		branch, _ := src["branch"].(map[string]any)
		name, _ := branch["name"].(string)
		if name == "" {
			status := s.probeStatus
			if status == 0 {
				status = http.StatusBadRequest
			}
			fail(status, "source: This field is required.")
			return
		}
		s.open[name] = id
		reply(http.StatusCreated, pr(id))
	case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, pullsPath+"/"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "%d", &id); err != nil {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		reply(http.StatusOK, pr(id))
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/") &&
		strings.HasSuffix(r.URL.Path, "/diffstat"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "/diffstat"), "%d", &id); err != nil {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		page(s.diffstat[id])
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/") &&
		!strings.Contains(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "/"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "%d", &id); err != nil {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		if d, ok := s.prDetail[id]; ok {
			reply(http.StatusOK, d)
			return
		}
		reply(http.StatusOK, pr(id))
	case r.Method == http.MethodGet && r.URL.Path == "/user" && s.bbcUser != nil:
		reply(http.StatusOK, s.bbcUser)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, pullsPath+"/") &&
		strings.HasSuffix(r.URL.Path, "/comments"):
		var id int
		if _, err := fmt.Sscanf(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, pullsPath+"/"), "/comments"), "%d", &id); err != nil {
			fail(http.StatusNotFound, "Not Found")
			return
		}
		page(s.bbcComments[id])
	default:
		fail(http.StatusNotFound, "Not Found")
	}
}

func (s *bbServer) html(id int) string {
	return fmt.Sprintf("https://bitbucket.example/%s/%s/pull-requests/%d", s.workspace, s.repo, id)
}

// bbLocked runs f with the server's mutex held: tests set scripted state through it.
func (s *bbServer) bbLocked(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// bbOpen returns a copy of the open pull requests.
func (s *bbServer) bbOpen() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.open)
}

func (s *bbServer) recorded() []bbRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bbRequest(nil), s.requests...)
}

// bbOnly returns the recorded requests with the given method.
func (s *bbServer) bbOnly(method string) []bbRequest {
	var out []bbRequest
	for _, r := range s.recorded() {
		if r.Method == method {
			out = append(out, r)
		}
	}
	return out
}

// bbRequireTools skips the test when the script's tools are not installed.
func bbRequireTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range append([]string{"sh", "curl", "jq"}, tools...) {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not found on PATH: the Bitbucket hook tests need sh, curl and jq", tool)
		}
	}
}

// bbResult is the outcome of one hook run.
type bbResult struct {
	Stdout, Stderr string
	Code           int
}

// bbRunHook runs the script with stdin, a minimal environment plus env, in dir.
func bbRunHook(t *testing.T, dir, stdin string, env ...string) bbResult {
	t.Helper()
	script := embeddedScriptFile(t, bbScript)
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
	res := bbResult{}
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

// bbInput builds a mill/hook@1 document; extra fields override the defaults.
func bbInput(t *testing.T, extra map[string]any) string {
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
		"remote_url":    "git@bitbucket.org:acme/widgets.git",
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

func bbEnv(s *bbServer) []string {
	return []string{"MILL_BITBUCKET_API=" + s.srv.URL, "BITBUCKET_TOKEN=test-token"}
}

func bbExpectSuccess(t *testing.T, res bbResult, wantURL string) {
	t.Helper()
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	if got := strings.TrimSpace(res.Stdout); got != wantURL {
		t.Fatalf("stdout = %q, want the PR url %q", got, wantURL)
	}
}

// bbDig follows keys through nested JSON objects.
func bbDig(v any, keys ...string) any {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func TestBitbucketScriptUsesOnlyGitCurlAndJq(t *testing.T) {
	src := string(embeddedScript(t, bbScript))
	if !strings.HasPrefix(src, "#!/bin/sh\n") {
		t.Fatalf("%s must start with #!/bin/sh", bbScript)
	}
	for _, forbidden := range []string{"bb ", "python", "perl", "node ", "wget", "ruby"} {
		for _, line := range strings.Split(src, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			if strings.Contains(line, forbidden) {
				t.Errorf("%s uses %q: only sh, git, curl and jq are allowed: %s", bbScript, forbidden, line)
			}
		}
	}
}

func TestBitbucketFindQueryIsEncodedAndFiltersOpenPRsFromBranch(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...)
	bbExpectSuccess(t, res, s.html(100))

	gets := s.bbOnly(http.MethodGet)
	if len(gets) != 1 {
		t.Fatalf("lookups = %+v, want one GET", gets)
	}
	g := gets[0]
	if g.Path != "/repositories/acme/widgets/pullrequests" {
		t.Fatalf("lookup path = %q", g.Path)
	}
	if want := `source.branch.name="mill/g1/feature" AND state="OPEN"`; g.Q != want {
		t.Fatalf("q = %q, want %q", g.Q, want)
	}
	if strings.ContainsAny(g.RawQuery, "\" ") {
		t.Fatalf("raw query %q is not URL-encoded", g.RawQuery)
	}
	if !strings.Contains(g.RawQuery, "%22") {
		t.Fatalf("raw query %q: want the quotes encoded as %%22", g.RawQuery)
	}
}

func TestBitbucketCreatesDraftPRWhenNoneIsOpen(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...)
	bbExpectSuccess(t, res, s.html(100))

	posts := s.bbOnly(http.MethodPost)
	if len(posts) != 1 {
		t.Fatalf("POSTs = %+v, want one", posts)
	}
	p := posts[0]
	if p.Path != "/repositories/acme/widgets/pullrequests" {
		t.Fatalf("POST path = %q", p.Path)
	}
	checks := map[string]any{
		"title":       bbDig(p.Body, "title"),
		"description": bbDig(p.Body, "description"),
		"source":      bbDig(p.Body, "source", "branch", "name"),
		"destination": bbDig(p.Body, "destination", "branch", "name"),
		"draft":       bbDig(p.Body, "draft"),
	}
	want := map[string]any{
		"title":       "Add the feature",
		"description": "Implements the feature.",
		"source":      "mill/g1/feature",
		"destination": "main",
		"draft":       true,
	}
	for k, w := range want {
		if checks[k] != w {
			t.Errorf("POST %s = %v, want %v (body %v)", k, checks[k], w, p.Body)
		}
	}
	if n := len(s.bbOnly(http.MethodPut)); n != 0 {
		t.Fatalf("%d PUTs, want none", n)
	}
}

func TestBitbucketUpdatesExistingPRWithoutDuplicate(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"title": "New title"}), bbEnv(s)...)
	bbExpectSuccess(t, res, s.html(7))

	if posts := s.bbOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v with an open PR, want none", posts)
	}
	puts := s.bbOnly(http.MethodPut)
	if len(puts) != 1 || puts[0].Path != "/repositories/acme/widgets/pullrequests/7" {
		t.Fatalf("PUTs = %+v, want one to pullrequests/7", puts)
	}
	b := puts[0].Body
	if bbDig(b, "title") != "New title" || bbDig(b, "description") != "Implements the feature." ||
		bbDig(b, "destination", "branch", "name") != "main" {
		t.Fatalf("PUT body = %v, want title, description and destination", b)
	}
}

func TestBitbucketSecondRunUpdatesWhatFirstCreated(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...), s.html(100))
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...), s.html(100))
	if posts, puts := s.bbOnly(http.MethodPost), s.bbOnly(http.MethodPut); len(posts) != 1 || len(puts) != 1 {
		t.Fatalf("POSTs %d, PUTs %d; want one create then one update", len(posts), len(puts))
	}
}

func TestBitbucketUpdateRetargetsToNewBase(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 9 })
	in := bbInput(t, map[string]any{"event": "update", "base_branch": "main", "previous_base_branch": "mill/g1/parent"})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), in, bbEnv(s)...), s.html(9))
	puts := s.bbOnly(http.MethodPut)
	if len(puts) != 1 || bbDig(puts[0].Body, "destination", "branch", "name") != "main" {
		t.Fatalf("PUTs = %+v, want one retargeting to main", puts)
	}
}

func TestBitbucketStackedDescriptionNamesParentPR(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/parent"] = 42 })
	in := bbInput(t, map[string]any{"base_branch": "mill/g1/parent", "parent_review_branch": "mill/g1/parent"})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), in, bbEnv(s)...), s.html(101))

	posts := s.bbOnly(http.MethodPost)
	if len(posts) != 1 {
		t.Fatalf("POSTs = %+v, want one", posts)
	}
	desc, _ := bbDig(posts[0].Body, "description").(string)
	if !strings.HasPrefix(desc, "Stacked on #42: merge that first") {
		t.Fatalf("description = %q, want it to start with the parent PR", desc)
	}
	if !strings.HasSuffix(desc, "Implements the feature.") {
		t.Fatalf("description = %q, want the task description after the prefix", desc)
	}
	if got := bbDig(posts[0].Body, "destination", "branch", "name"); got != "mill/g1/parent" {
		t.Fatalf("destination = %v, want the parent's review branch", got)
	}
}

func TestBitbucketResolvesWorkspaceRepoFromRemoteURL(t *testing.T) {
	bbRequireTools(t)
	for _, url := range []string{
		"git@bitbucket.org:acme/widgets.git",
		"git@bitbucket.org:acme/widgets",
		"https://bitbucket.org/acme/widgets.git",
		"https://bitbucket.org/acme/widgets",
		"https://alice@bitbucket.org/acme/widgets.git",
		"https://alice@bitbucket.org/acme/widgets",
	} {
		t.Run(url, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"remote_url": url}), bbEnv(s)...)
			bbExpectSuccess(t, res, s.html(100))
		})
	}
}

func TestBitbucketBearerAuthWithTokenOnly(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...), s.html(100))
	for _, r := range s.recorded() {
		if r.Auth != "Bearer test-token" {
			t.Fatalf("%s %s Authorization = %q, want Bearer test-token", r.Method, r.Path, r.Auth)
		}
	}
}

func TestBitbucketBasicAuthWithUserAndToken(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("alice@example.com:test-token"))
	})
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), append(bbEnv(s), "BITBUCKET_USER=alice@example.com")...)
	bbExpectSuccess(t, res, s.html(100))
	reqs := s.recorded()
	if len(reqs) == 0 {
		t.Fatal("no requests recorded")
	}
	var wantAuth string
	s.bbLocked(func() { wantAuth = s.wantAuth })
	for _, r := range reqs {
		if r.Auth != wantAuth {
			t.Fatalf("%s %s Authorization = %q, want %q", r.Method, r.Path, r.Auth, wantAuth)
		}
	}
}

func TestBitbucketHookKeepsTokenOffCurlArgs(t *testing.T) {
	bbRequireTools(t)
	realCurl, err := exec.LookPath("curl")
	if err != nil {
		t.Fatal(err)
	}
	const token = `s3cr3t-"tok\en`
	for _, tc := range []struct {
		name     string
		env      []string
		wantAuth string
	}{
		{"bearer", nil, "Bearer " + token},
		{"basic", []string{"BITBUCKET_USER=alice@example.com"},
			"Basic " + base64.StdEncoding.EncodeToString([]byte("alice@example.com:"+token))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A fake curl first on PATH: records each argument on its own line, then runs the real one.
			bin := t.TempDir()
			argLog := filepath.Join(t.TempDir(), "curl-args")
			fake := fmt.Sprintf("#!/bin/sh\nfor a in \"$@\"; do printf '%%s\\n' \"$a\" >>'%s'; done\nexec '%s' \"$@\"\n", argLog, realCurl)
			testenv.WriteExecutable(t, filepath.Join(bin, "curl"), []byte(fake))
			s := bbNewServer(t, "acme", "widgets")
			s.bbLocked(func() { s.wantAuth = tc.wantAuth })
			s.bbLocked(func() { s.open["mill/g1/feature"] = 7 }) // exercises a PUT with a request body too
			env := append([]string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"MILL_BITBUCKET_API=" + s.srv.URL,
				"BITBUCKET_TOKEN=" + token,
			}, tc.env...)
			bbExpectSuccess(t, bbRunHook(t, t.TempDir(), bbInput(t, nil), env...), s.html(7))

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
			if len(reqs) != 2 {
				t.Fatalf("requests = %+v, want a lookup and an update", reqs)
			}
			for _, r := range reqs {
				if r.Auth != tc.wantAuth {
					t.Errorf("%s %s Authorization = %q, want %q", r.Method, r.Path, r.Auth, tc.wantAuth)
				}
			}
			if puts := s.bbOnly(http.MethodPut); len(puts) != 1 || bbDig(puts[0].Body, "title") != "Add the feature" {
				t.Fatalf("PUTs = %+v, want one carrying the request body", puts)
			}
		})
	}
}

func TestBitbucketMissingTokenFailsWithWhatToSet(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), "MILL_BITBUCKET_API="+s.srv.URL)
	if res.Code != 1 || !strings.Contains(res.Stderr, "set BITBUCKET_TOKEN") {
		t.Fatalf("exit %d, stderr %q; want 1 and what to set", res.Code, res.Stderr)
	}
	if reqs := s.recorded(); len(reqs) != 0 {
		t.Fatalf("requests = %+v without a token, want none", reqs)
	}
}

func TestBitbucketHTTPErrorReportsStatusAndMessage(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), "MILL_BITBUCKET_API="+s.srv.URL, "BITBUCKET_TOKEN=wrong")
	if res.Code == 0 {
		t.Fatal("exit 0 with a bad token, want non-zero")
	}
	if !strings.Contains(res.Stderr, "401") || !strings.Contains(res.Stderr, "Token is invalid") {
		t.Fatalf("stderr = %q, want the status and the message", res.Stderr)
	}
	if posts := s.bbOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v after a failed lookup, want none", posts)
	}
}

// bbGitRepo makes a temporary git repository whose origin is url.
func bbGitRepo(t *testing.T, url string) string {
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

func TestBitbucketCheckModeSucceedsWithRepositoryAccess(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	dir := bbGitRepo(t, "https://alice@bitbucket.org/acme/widgets.git")
	res := bbRunHook(t, dir, "", append(bbEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	reqs := s.recorded()
	if len(reqs) != 3 || reqs[0].Method != http.MethodGet || reqs[0].Path != "/repositories/acme/widgets" {
		t.Fatalf("requests = %+v, want GET /repositories/acme/widgets then the two probes", reqs)
	}
}

func TestBitbucketCheckModeFailsWithoutRepositoryAccess(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.noRepo = true })
	dir := bbGitRepo(t, "git@bitbucket.org:acme/widgets.git")
	res := bbRunHook(t, dir, "", append(bbEnv(s), "MILL_HOOK_CHECK=1")...)
	if res.Code == 0 {
		t.Fatal("exit 0 without repository access, want non-zero")
	}
	if !strings.Contains(res.Stderr, "404") || !strings.Contains(res.Stderr, "Repository not found") {
		t.Fatalf("stderr = %q, want the status and the message", res.Stderr)
	}
	if n := len(s.bbOnly(http.MethodPost)) + len(s.bbOnly(http.MethodPut)); n != 0 {
		t.Fatalf("check mode changed %d PRs, want none", n)
	}
}

func TestBitbucketCheckModeFailsWithoutToken(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	dir := bbGitRepo(t, "git@bitbucket.org:acme/widgets.git")
	res := bbRunHook(t, dir, "", "MILL_BITBUCKET_API="+s.srv.URL, "MILL_HOOK_CHECK=1")
	if res.Code != 1 || !strings.Contains(res.Stderr, "set BITBUCKET_TOKEN") {
		t.Fatalf("exit %d, stderr %q; want 1 and what to set", res.Code, res.Stderr)
	}
	if reqs := s.recorded(); len(reqs) != 0 {
		t.Fatalf("requests = %+v without a token, want none", reqs)
	}
}

func TestBitbucketCheckModeFailsWithoutTools(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found on PATH: the Bitbucket hook tests need sh")
	}
	// A PATH holding only sh: curl and jq are missing.
	bin := t.TempDir()
	if err := os.Symlink(sh, filepath.Join(bin, "sh")); err != nil {
		t.Fatal(err)
	}
	script := embeddedScriptFile(t, bbScript)
	cmd := exec.Command(sh, script)
	cmd.Dir = t.TempDir()
	cmd.Env = []string{"PATH=" + bin, "BITBUCKET_TOKEN=test-token", "MILL_HOOK_CHECK=1", "TMPDIR=" + t.TempDir()}
	cmd.Stdin = strings.NewReader("")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("check passed without curl and jq: %s", out)
	}
	if !strings.Contains(string(out), "curl not found") {
		t.Fatalf("output = %q, want the missing tool named", out)
	}
}

func TestBitbucketScriptPassesShellcheck(t *testing.T) {
	if _, err := exec.LookPath("shellcheck"); err != nil {
		t.Skip("shellcheck not found on PATH")
	}
	cmd := exec.Command("shellcheck", "-s", "sh", bbScript)
	cmd.Dir = embeddedScriptDir(t, bbScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("shellcheck -s sh %s: %v\n%s", bbScript, err, out)
	}
}

// bbStatusOut is the mill/status@1 object the status event prints.
type bbStatusOut struct {
	Schema string `json:"schema"`
	State  string `json:"state"`
	URL    string `json:"url"`
	Checks []struct {
		Name    string  `json:"name"`
		URL     string  `json:"url"`
		State   string  `json:"state"`
		Summary *string `json:"summary"`
		Log     *string `json:"log"`
	} `json:"checks"`
}

const bbHeadSHA = "0123456789abcdef0123456789abcdef01234567"

// bbRunStatus runs the status event and decodes its stdout, which must be one JSON object.
func bbRunStatus(t *testing.T, s *bbServer) bbStatusOut {
	t.Helper()
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "status"}), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var out bbStatusOut
	dec := json.NewDecoder(strings.NewReader(res.Stdout))
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("stdout %q is not a JSON object: %v", res.Stdout, err)
	}
	if dec.More() {
		t.Fatalf("stdout %q holds more than one JSON value", res.Stdout)
	}
	if out.Schema != "mill/status@1" {
		t.Fatalf("schema = %q, want mill/status@1", out.Schema)
	}
	if n := len(s.bbOnly(http.MethodPost)) + len(s.bbOnly(http.MethodPut)); n != 0 {
		t.Fatalf("the status event changed %d PRs, want none", n)
	}
	return out
}

func bbStatus(state, key, name, url, desc string) map[string]any {
	st := map[string]any{"state": state, "key": key, "url": url, "description": desc}
	if name != "" {
		st["name"] = name
	}
	return st
}

func TestBbStatusFailedGivesFailureWithNameURLAndSummary(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("SUCCESSFUL", "lint", "Lint", "https://ci.example/lint", "ok"),
			bbStatus("FAILED", "unit", "Unit tests", "https://ci.example/unit", "3 tests failed"),
			bbStatus("INPROGRESS", "e2e", "", "https://ci.example/e2e", "running"),
		}
	})
	out := bbRunStatus(t, s)
	if out.State != "failure" {
		t.Fatalf("state = %q, want failure", out.State)
	}
	if out.URL != s.html(7) {
		t.Fatalf("url = %q, want the open PR's link %q", out.URL, s.html(7))
	}
	if len(out.Checks) != 3 {
		t.Fatalf("checks = %+v, want 3", out.Checks)
	}
	f := out.Checks[1]
	if f.Name != "Unit tests" || f.URL != "https://ci.example/unit" || f.State != "failure" ||
		f.Summary == nil || *f.Summary != "3 tests failed" {
		t.Fatalf("failed check = %+v, want name, url, failure and the description as summary", f)
	}
	if c := out.Checks[0]; c.State != "success" || c.Summary != nil {
		t.Fatalf("successful check = %+v, want success without a summary", c)
	}
	if c := out.Checks[2]; c.Name != "e2e" || c.State != "pending" {
		t.Fatalf("in-progress check = %+v, want the key as name and pending", c)
	}
}

func TestBbStatusStoppedIsFailureAndSummaryIsCut(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	long := strings.Repeat("é", 2000) // 4000 bytes
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{bbStatus("STOPPED", "build", "Build", "https://ci.example/b", long)}
	})
	out := bbRunStatus(t, s)
	if out.State != "failure" || len(out.Checks) != 1 || out.Checks[0].Summary == nil {
		t.Fatalf("status = %+v, want one failed check with a summary", out)
	}
	sum := *out.Checks[0].Summary
	if len(sum) > 2048 || len(sum) < 2046 || !strings.HasPrefix(long, sum) {
		t.Fatalf("summary is %d bytes, want the description cut to at most 2048 on a character boundary", len(sum))
	}
	if out.URL != "" {
		t.Fatalf("url = %q without an open PR, want none", out.URL)
	}
}

func TestBbStatusInProgressAndSuccessfulGivesPending(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("SUCCESSFUL", "lint", "Lint", "https://ci.example/lint", ""),
			bbStatus("INPROGRESS", "unit", "Unit", "https://ci.example/unit", ""),
		}
	})
	if out := bbRunStatus(t, s); out.State != "pending" {
		t.Fatalf("state = %q, want pending", out.State)
	}
}

func TestBbStatusAllSuccessfulGivesSuccess(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("SUCCESSFUL", "lint", "Lint", "https://ci.example/lint", ""),
			bbStatus("SUCCESSFUL", "unit", "Unit", "https://ci.example/unit", ""),
		}
	})
	out := bbRunStatus(t, s)
	if out.State != "success" || len(out.Checks) != 2 {
		t.Fatalf("status = %+v, want success with two checks", out)
	}
}

func TestBbStatusNoStatusesGivesNone(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	out := bbRunStatus(t, s)
	if out.State != "none" || len(out.Checks) != 0 {
		t.Fatalf("status = %+v, want none with no checks", out)
	}
}

func TestBbStatusFollowsNextPages(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.pageSize = 2 })
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("SUCCESSFUL", "a", "A", "https://ci.example/a", ""),
			bbStatus("SUCCESSFUL", "b", "B", "https://ci.example/b", ""),
			bbStatus("SUCCESSFUL", "c", "C", "https://ci.example/c", ""),
			bbStatus("FAILED", "d", "D", "https://ci.example/d", "broken"),
			bbStatus("SUCCESSFUL", "e", "E", "https://ci.example/e", ""),
		}
	})
	out := bbRunStatus(t, s)
	if out.State != "failure" || len(out.Checks) != 5 {
		t.Fatalf("status = %+v, want all 5 checks across pages and failure", out)
	}
}

func TestBbStatusFailsWhenStatusesAreRefused(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.statusesStatus = http.StatusForbidden })
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "status"}), bbEnv(s)...)
	if res.Code == 0 || res.Stdout != "" || !strings.Contains(res.Stderr, "403") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want a failure naming 403 and no output", res.Code, res.Stdout, res.Stderr)
	}
}

// bbRunCheck runs check mode in a temporary repository whose origin is the fake repository.
func bbRunCheck(t *testing.T, s *bbServer, env ...string) bbResult {
	t.Helper()
	dir := bbGitRepo(t, "git@bitbucket.org:acme/widgets.git")
	return bbRunHook(t, dir, "", append(append(bbEnv(s), "MILL_HOOK_CHECK=1"), env...)...)
}

func TestBbCheckPassesOnProbeAnswered400(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunCheck(t, s)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	posts := s.bbOnly(http.MethodPost)
	if len(posts) != 2 || posts[0].Path != "/repositories/acme/widgets/pullrequests" || len(posts[0].Body) != 0 {
		t.Fatalf("POSTs = %+v, want an empty {} to pullrequests then the status probe", posts)
	}
	if open := s.bbOpen(); len(open) != 0 {
		t.Fatalf("check mode opened PRs %v, want none", open)
	}
}

func TestBbCheckFailsOnProbeRefusedWithWhatToGrant(t *testing.T) {
	bbRequireTools(t, "git")
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			s.bbLocked(func() { s.probeStatus = code })
			res := bbRunCheck(t, s)
			want := "the token cannot create pull requests: give it Pull requests: Write on acme/widgets"
			if res.Code == 0 || !strings.Contains(res.Stderr, want) {
				t.Fatalf("exit %d, stderr %q; want a failure saying %q", res.Code, res.Stderr, want)
			}
		})
	}
}

func TestBbCheckFailsOnOtherProbeAnswerWithTheCode(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.probeStatus = http.StatusInternalServerError })
	res := bbRunCheck(t, s)
	if res.Code == 0 || !strings.Contains(res.Stderr, "500") {
		t.Fatalf("exit %d, stderr %q; want a failure naming 500", res.Code, res.Stderr)
	}
}

func TestBbCheckStatusEventReadsDefaultBranchStatuses(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunCheck(t, s, "MILL_HOOK_EVENT=status")
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	var found bool
	for _, r := range s.bbOnly(http.MethodGet) {
		if r.Path == "/repositories/acme/widgets/commit/main/statuses" {
			found = true
		}
	}
	if !found {
		t.Fatalf("requests = %+v, want a GET of the main branch statuses", s.recorded())
	}
}

func TestBbCheckStatusEventFailsWhenDefaultBranchStatusesRefused(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.statusesStatus = http.StatusForbidden })
	res := bbRunCheck(t, s, "MILL_HOOK_EVENT=status")
	if res.Code == 0 || !strings.Contains(res.Stderr, "Repositories: Read") ||
		!strings.Contains(res.Stderr, "Pipelines: Read") || !strings.Contains(res.Stderr, "403") {
		t.Fatalf("exit %d, stderr %q; want a failure naming 403 and what to grant", res.Code, res.Stderr)
	}
}

func TestBbCheckWithoutStatusEventSkipsStatuses(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.statusesStatus = http.StatusForbidden })
	if res := bbRunCheck(t, s); res.Code != 0 {
		t.Fatalf("exit %d, want 0 when statuses are not needed\nstderr: %s", res.Code, res.Stderr)
	}
}

func TestBbDraftDefaultsToTrue(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...), s.html(100))
	posts := s.bbOnly(http.MethodPost)
	if len(posts) != 1 || bbDig(posts[0].Body, "draft") != true {
		t.Fatalf("POSTs = %+v, want one with draft true", posts)
	}
}

func TestBbDraftZeroCreatesNormalPR(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), append(bbEnv(s), "MILL_BITBUCKET_DRAFT=0")...)
	bbExpectSuccess(t, res, s.html(100))
	posts := s.bbOnly(http.MethodPost)
	if len(posts) != 1 || bbDig(posts[0].Body, "draft") != false {
		t.Fatalf("POSTs = %+v, want one with draft false", posts)
	}
}

func TestBitbucketStatusForCIProbeSkipsPRLookup(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		// An open PR from the branch must not be looked up or reported.
		s.open["mill/g1/ci-probe"] = 4
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("FAILED", "unit", "Unit tests", "https://ci.example/unit", "3 tests failed"),
		}
	})
	in := bbInput(t, map[string]any{"event": "status", "ci_probe": true, "task_id": "", "title": "",
		"description": "", "review_branch": "mill/g1/ci-probe"})
	res := bbRunHook(t, t.TempDir(), in, bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(res.Stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON object: %v\n%s", err, res.Stdout)
	}
	if doc["schema"] != "mill/status@1" || doc["state"] != "failure" {
		t.Fatalf("stdout = %s, want a mill/status@1 object with state failure", res.Stdout)
	}
	if url, ok := doc["url"]; !ok || url != "" {
		t.Fatalf("url = %v (present %t), want \"\" for a CI probe", url, ok)
	}
	var paths []string
	for _, r := range s.recorded() {
		if strings.HasSuffix(r.Path, "/pullrequests") {
			t.Fatalf("request %s %s?%s: a CI probe must not list pull requests", r.Method, r.Path, r.RawQuery)
		}
		paths = append(paths, r.Path)
	}
	want := []string{"/repositories/acme/widgets/commit/" + bbHeadSHA + "/statuses"}
	if strings.Join(paths, " ") != strings.Join(want, " ") {
		t.Fatalf("requests = %v, want %v", paths, want)
	}
}

// bbMergeFirst builds one merge_first item of the hook document.
func bbMergeFirst(taskID, branch string, pr int, landed bool) map[string]any {
	return map[string]any{"task_id": taskID, "review_branch": branch, "pr_number": pr,
		"pr_url": "", "landed": landed}
}

// bbTasks returns a copy of the tasks of pull request id as content -> state.
func (s *bbServer) bbTasks(id int) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for _, task := range s.tasks[id] {
		raw, _ := bbDig(task, "content", "raw").(string)
		if _, dup := out[raw]; dup {
			s.t.Errorf("pull request %d holds the task %q twice", id, raw)
		}
		out[raw], _ = task["state"].(string)
	}
	return out
}

// bbExpectNoDraftChange fails when any request after the create carries the draft flag.
func bbExpectNoDraftChange(t *testing.T, s *bbServer) {
	t.Helper()
	for _, r := range s.recorded() {
		create := r.Method == http.MethodPost && r.Path == "/repositories/acme/widgets/pullrequests"
		if _, ok := r.Body["draft"]; ok && !create {
			t.Errorf("%s %s changes the draft flag: %v", r.Method, r.Path, r.Body)
		}
	}
}

// bbBuildStatuses returns the bodies of the build statuses posted for head.
func (s *bbServer) bbBuildStatuses(head string) []map[string]any {
	var out []map[string]any
	for _, r := range s.bbOnly(http.MethodPost) {
		if r.Path == "/repositories/acme/widgets/commit/"+head+"/statuses/build" {
			out = append(out, r.Body)
		}
	}
	return out
}

func TestBitbucketMergeFirstCreatesTasksOnPublish(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	in := bbInput(t, map[string]any{
		"base_branch":          "mill/g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first": []any{
			bbMergeFirst("g1/parent", "mill/g1/parent", 42, false),
			bbMergeFirst("g1/other", "mill/g1/other", 0, false),
			bbMergeFirst("g1/done", "mill/g1/done", 40, true),
		},
	})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), in, bbEnv(s)...), s.html(100))

	want := map[string]string{
		"Merge #42 (g1/parent) first":          "UNRESOLVED",
		"Merge mill/g1/other (g1/other) first": "UNRESOLVED",
	}
	if got := s.bbTasks(100); !maps.Equal(got, want) {
		t.Fatalf("tasks = %v, want %v", got, want)
	}
	var taskPosts int
	for _, r := range s.bbOnly(http.MethodPost) {
		if r.Path == "/repositories/acme/widgets/pullrequests/100/tasks" {
			taskPosts++
		}
	}
	if taskPosts != 2 {
		t.Fatalf("%d task POSTs, want one per unlanded item (2)", taskPosts)
	}
	bbExpectNoDraftChange(t, s)
}

func TestBitbucketMergeFirstResolvesTaskOnUpdate(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.pageSize = 1 }) // the task list spans pages
	items := func(parentLanded bool) []any {
		return []any{
			bbMergeFirst("g1/parent", "mill/g1/parent", 42, parentLanded),
			bbMergeFirst("g1/other", "mill/g1/other", 43, false),
		}
	}
	publish := bbInput(t, map[string]any{"base_branch": "mill/g1/parent", "merge_first": items(false)})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), publish, bbEnv(s)...), s.html(100))
	// Someone deleted the other item's task: the update creates it again.
	s.bbLocked(func() { s.tasks[100] = s.tasks[100][:1] })

	update := bbInput(t, map[string]any{"event": "update", "base_branch": "mill/g1/parent", "merge_first": items(true)})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), update, bbEnv(s)...), s.html(100))
	want := map[string]string{
		"Merge #42 (g1/parent) first": "RESOLVED",
		"Merge #43 (g1/other) first":  "UNRESOLVED",
	}
	if got := s.bbTasks(100); !maps.Equal(got, want) {
		t.Fatalf("tasks after update = %v, want %v", got, want)
	}

	// A second update changes nothing: no duplicates, no repeated resolve.
	before := len(s.recorded())
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), update, bbEnv(s)...), s.html(100))
	if got := s.bbTasks(100); !maps.Equal(got, want) {
		t.Fatalf("tasks after a second update = %v, want %v", got, want)
	}
	for _, r := range s.recorded()[before:] {
		if strings.Contains(r.Path, "/tasks") && r.Method != http.MethodGet {
			t.Errorf("second update sent %s %s, want only task reads", r.Method, r.Path)
		}
	}
	bbExpectNoDraftChange(t, s)
}

func TestBitbucketMergeOrderStatusInProgressThenSuccessful(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	stacked := bbInput(t, map[string]any{
		"base_branch":          "mill/g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first": []any{
			bbMergeFirst("g1/parent", "mill/g1/parent", 42, false),
			bbMergeFirst("g1/other", "mill/g1/other", 43, false),
		},
	})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), stacked, bbEnv(s)...), s.html(100))
	retargeted := bbInput(t, map[string]any{
		"event":                "update",
		"base_branch":          "main",
		"previous_base_branch": "mill/g1/parent",
		"merge_first": []any{
			bbMergeFirst("g1/parent", "mill/g1/parent", 42, true),
			bbMergeFirst("g1/other", "mill/g1/other", 43, true),
		},
	})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), retargeted, bbEnv(s)...), s.html(100))

	got := s.bbBuildStatuses(bbHeadSHA)
	if len(got) != 2 {
		t.Fatalf("build statuses = %v, want one per run", got)
	}
	want := []map[string]any{
		{"key": "mill-merge-order", "name": "mill/merge-order", "url": s.html(100), "state": "INPROGRESS", "description": "waits for #42, #43"},
		{"key": "mill-merge-order", "name": "mill/merge-order", "url": s.html(100), "state": "SUCCESSFUL"},
	}
	for i, w := range want {
		for k, v := range w {
			if got[i][k] != v {
				t.Errorf("status %d %s = %v, want %v (body %v)", i, k, got[i][k], v, got[i])
			}
		}
	}
	bbExpectNoDraftChange(t, s)
}

// bbPR is a full pull request object of the fake API.
func bbPR(id int, state, source, dest string) map[string]any {
	return map[string]any{
		"id":          id,
		"state":       state,
		"title":       fmt.Sprintf("PR %d", id),
		"source":      map[string]any{"branch": map[string]any{"name": source}},
		"destination": map[string]any{"branch": map[string]any{"name": dest}},
		"links":       map[string]any{"html": map[string]string{"href": fmt.Sprintf("https://bitbucket.example/acme/widgets/pull-requests/%d", id)}},
	}
}

// bbQuery builds a mill/forge-query@1 document for event; extra fields are added.
func bbQuery(t *testing.T, event string, extra map[string]any) string {
	t.Helper()
	doc := map[string]any{
		"schema":      "mill/forge-query@1",
		"event":       event,
		"remote":      "origin",
		"remote_url":  "git@bitbucket.org:acme/widgets.git",
		"base_branch": "main",
	}
	maps.Copy(doc, extra)
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestBitbucketPRStateMapsEachState(t *testing.T) {
	bbRequireTools(t)
	url := func(id int) string { return fmt.Sprintf("https://bitbucket.example/acme/widgets/pull-requests/%d", id) }
	cases := []struct {
		name string
		prs  []map[string]any
		want prStateDoc
	}{
		{"MERGED", []map[string]any{bbPR(7, "MERGED", "mill/g1/a", "main")},
			prStateDoc{"mill/pr-state@1", 7, "merged", "main", url(7)}},
		{"DECLINED", []map[string]any{bbPR(8, "DECLINED", "mill/g1/a", "release")},
			prStateDoc{"mill/pr-state@1", 8, "closed", "release", url(8)}},
		{"SUPERSEDED", []map[string]any{bbPR(9, "SUPERSEDED", "mill/g1/a", "main")},
			prStateDoc{"mill/pr-state@1", 9, "closed", "main", url(9)}},
		{"OPEN", []map[string]any{bbPR(10, "OPEN", "mill/g1/a", "progress/g1")},
			prStateDoc{"mill/pr-state@1", 10, "open", "progress/g1", url(10)}},
		{"none", []map[string]any{bbPR(11, "OPEN", "mill/g1/other", "main")},
			prStateDoc{"mill/pr-state@1", 0, "none", "", ""}},
		{"newest wins", []map[string]any{bbPR(3, "DECLINED", "mill/g1/a", "main"), bbPR(12, "MERGED", "mill/g1/a", "main")},
			prStateDoc{"mill/pr-state@1", 12, "merged", "main", url(12)}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			s.bbLocked(func() { s.prs = c.prs })
			res := bbRunHook(t, t.TempDir(), bbQuery(t, "pr-state", map[string]any{"branch": "mill/g1/a"}), bbEnv(s)...)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			var got prStateDoc
			decodeOne(t, res.Stdout, &got)
			if got != c.want {
				t.Fatalf("pr-state = %+v, want %+v", got, c.want)
			}
			gets := s.bbOnly(http.MethodGet)
			if len(gets) != 1 || gets[0].Q != `source.branch.name="mill/g1/a"` {
				t.Fatalf("GETs = %+v, want one lookup of source branch mill/g1/a", gets)
			}
			for _, st := range []string{"OPEN", "MERGED", "DECLINED", "SUPERSEDED"} {
				if !strings.Contains(gets[0].RawQuery, "state="+st) {
					t.Fatalf("query %q does not ask for state %s", gets[0].RawQuery, st)
				}
			}
		})
	}
}

func TestBitbucketPRListKeepsOpenPRsMatchingPattern(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.prs = []map[string]any{
			bbPR(1, "OPEN", "progress/g66", "main"),
			bbPR(2, "OPEN", "review/g1/a", "main"),
			bbPR(3, "MERGED", "progress/g65", "main"),
			bbPR(4, "OPEN", "progress/g67", "release"),
			bbPR(5, "DECLINED", "progress/g64", "main"),
		}
		s.pageSize = 2
	})
	res := bbRunHook(t, t.TempDir(), bbQuery(t, "pr-list", map[string]any{"branch_pattern": "progress/*"}), bbEnv(s)...)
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
		first.URL != "https://bitbucket.example/acme/widgets/pull-requests/1" || first.Title != "PR 1" {
		t.Fatalf("prs[0] = %+v, want #1 from progress/g66 to main", first)
	}
	if second.Number != 4 || second.Branch != "progress/g67" || second.Target != "release" {
		t.Fatalf("prs[1] = %+v, want #4 from progress/g67 to release", second)
	}
}

func TestBitbucketPRStateAndPRListFailOnHTTPError(t *testing.T) {
	bbRequireTools(t)
	for _, in := range []string{
		`{"schema":"mill/forge-query@1","event":"pr-state","remote_url":"git@bitbucket.org:acme/widgets.git","branch":"mill/g1/a"}`,
		`{"schema":"mill/forge-query@1","event":"pr-list","remote_url":"git@bitbucket.org:acme/widgets.git","branch_pattern":"progress/*"}`,
	} {
		s := bbNewServer(t, "acme", "widgets")
		res := bbRunHook(t, t.TempDir(), in, "MILL_BITBUCKET_API="+s.srv.URL, "BITBUCKET_TOKEN=wrong")
		if res.Code == 0 {
			t.Fatalf("exit 0 on HTTP 401 for %s, want non-zero; stdout: %s", in, res.Stdout)
		}
		if !strings.Contains(res.Stderr, "bitbucket hook: ") || !strings.Contains(res.Stderr, "401") || !strings.Contains(res.Stderr, "Token is invalid") {
			t.Fatalf("stderr = %q, want a bitbucket hook message with the status and the message", res.Stderr)
		}
		if res.Stdout != "" {
			t.Fatalf("stdout = %q after an HTTP error, want nothing", res.Stdout)
		}
	}
}

// bbStackedInput is a publish document of a PR stacked on mill/g1/parent, with one dependency
// that has not landed and one that has.
func bbStackedInput(t *testing.T, event string) string {
	t.Helper()
	return bbInput(t, map[string]any{
		"event":                event,
		"base_branch":          "mill/g1/parent",
		"parent_review_branch": "mill/g1/parent",
		"merge_first": []any{
			bbMergeFirst("g1/parent", "mill/g1/parent", 42, false),
			bbMergeFirst("g1/done", "mill/g1/done", 40, true),
		},
	})
}

func TestBitbucketHookPublishesWhenMergeOrderStatusRefused(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.buildStatusStatus = http.StatusForbidden })
	res := bbRunHook(t, t.TempDir(), bbStackedInput(t, "publish"), bbEnv(s)...)
	bbExpectSuccess(t, res, s.html(100))
	for _, want := range []string{
		"bitbucket hook: warning: setting the mill/merge-order status on " + bbHeadSHA + " failed (HTTP 403: Your credentials lack one or more required privilege scopes.)",
		"give the token Repositories: Write on acme/widgets",
	} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want %q", res.Stderr, want)
		}
	}
	if got := s.bbTasks(100); got["Merge #42 (g1/parent) first"] != "UNRESOLVED" {
		t.Errorf("tasks = %v, want the task of #42 created despite the refused status", got)
	}
}

func TestBitbucketHookPublishesWhenPRTasksRefused(t *testing.T) {
	bbRequireTools(t)
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut} {
		t.Run(method, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			// An existing PR holding the open task of the landed dependency: an update lists,
			// resolves (PUT) and creates (POST) tasks.
			s.bbLocked(func() {
				s.open["mill/g1/feature"] = 100
				s.nextTask = 1
				s.tasks[100] = []map[string]any{{"id": 1, "content": map[string]any{"raw": "Merge #40 (g1/done) first"}, "state": "UNRESOLVED"}}
				s.tasksStatus[method] = http.StatusForbidden
			})
			res := bbRunHook(t, t.TempDir(), bbStackedInput(t, "update"), bbEnv(s)...)
			bbExpectSuccess(t, res, s.html(100))
			if !strings.Contains(res.Stderr, "bitbucket hook: warning: ") ||
				!strings.Contains(res.Stderr, "failed (HTTP 403: Your credentials lack one or more required privilege scopes.)") ||
				!strings.Contains(res.Stderr, "give the token Pull requests: Write on acme/widgets") {
				t.Fatalf("stderr = %q, want a warning naming 403 and Pull requests: Write", res.Stderr)
			}
			if method == http.MethodGet {
				if !strings.Contains(res.Stderr, "listing the tasks of pull request #100 failed") ||
					!strings.Contains(res.Stderr, "skipped resolving and creating the tasks of pull request #100") {
					t.Errorf("stderr = %q, want the refused listing and the skipped steps named", res.Stderr)
				}
				for _, r := range s.recorded() {
					if strings.Contains(r.Path, "/tasks") && r.Method != http.MethodGet {
						t.Errorf("sent %s %s after the task listing was refused, want none", r.Method, r.Path)
					}
				}
			}
			// The mill/merge-order status is still set.
			if got := s.bbBuildStatuses(bbHeadSHA); len(got) != 1 {
				t.Errorf("build statuses = %v, want one", got)
			}
		})
	}
}

func TestBitbucketHookCheckWarnsWhenTokenCannotSetStatuses(t *testing.T) {
	bbRequireTools(t, "git")
	for _, tc := range []struct {
		code int
		want string
	}{
		{http.StatusUnauthorized, "bitbucket hook: warning: the token cannot set build statuses (HTTP 401): give it Repositories: Write on acme/widgets; stacked PRs will get no mill/merge-order status"},
		{http.StatusForbidden, "bitbucket hook: warning: the token cannot set build statuses (HTTP 403): give it Repositories: Write on acme/widgets; stacked PRs will get no mill/merge-order status"},
		{http.StatusInternalServerError, "bitbucket hook: warning: could not confirm the token can set build statuses (HTTP 500)"},
		{http.StatusCreated, "bitbucket hook: warning: could not confirm the token can set build statuses (HTTP 201)"},
	} {
		t.Run(fmt.Sprint(tc.code), func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			s.bbLocked(func() { s.statusProbeStatus = tc.code })
			res := bbRunCheck(t, s)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
			}
			if !strings.Contains(res.Stderr, tc.want) {
				t.Errorf("stderr = %q, want %q", res.Stderr, tc.want)
			}
			if strings.Contains(res.Stdout, "build statuses") {
				t.Errorf("stdout = %q, want no claim of status write", res.Stdout)
			}
			if !strings.Contains(res.Stdout, "bitbucket hook: ok (acme/widgets; token may create pull requests)") {
				t.Errorf("stdout = %q, want the ok line", res.Stdout)
			}
		})
	}
}

func TestBitbucketHookCheckConfirmsStatusWrite(t *testing.T) {
	bbRequireTools(t, "git")
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunCheck(t, s)
	if res.Code != 0 || res.Stderr != "" {
		t.Fatalf("exit %d, stderr %q; want 0 and no warning", res.Code, res.Stderr)
	}
	want := "bitbucket hook: ok (acme/widgets; token may create pull requests; token may set build statuses)"
	if got := strings.TrimSpace(res.Stdout); got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
	var probes []bbRequest
	for _, r := range s.bbOnly(http.MethodPost) {
		if strings.HasSuffix(r.Path, "/statuses/build") {
			probes = append(probes, r)
		}
	}
	if len(probes) != 1 || probes[0].Path != "/repositories/acme/widgets/commit/main/statuses/build" || len(probes[0].Body) != 0 {
		t.Fatalf("status POSTs = %+v, want one empty {} to the main branch", probes)
	}
	if open := s.bbOpen(); len(open) != 0 {
		t.Fatalf("check mode opened PRs %v, want none", open)
	}
}

// bbFailedStep is a pipeline step whose result is name.
func bbFailedStep(uuid, result string) map[string]any {
	return map[string]any{"uuid": uuid, "state": map[string]any{"name": "COMPLETED", "result": map[string]any{"name": result}}}
}

func TestBbStatusFailingPipelineStepCarriesItsLogLines(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	var lines []string
	for i := 1; i <= 80; i++ {
		lines = append(lines, fmt.Sprintf("+ go test ./... line %03d", i))
	}
	lines = append(lines, "make: *** [test] Error 1")
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("SUCCESSFUL", "lint", "Lint", "https://bitbucket.example/acme/widgets/pipelines/results/41", "ok"),
			bbStatus("FAILED", "unit", "Unit tests", "https://bitbucket.example/acme/widgets/addon/pipelines/home#!/results/42", "failed"),
		}
		s.pipelines = map[string]bbPipeline{"42": {
			uuid: "{p-42}",
			steps: []map[string]any{
				bbFailedStep("{s-ok}", "SUCCESSFUL"),
				bbFailedStep("{s-fail}", "FAILED"),
			},
			logs: map[string]string{"{s-ok}": "should not appear\n", "{s-fail}": strings.Join(lines, "\n") + "\n"},
		}}
	})
	out := bbRunStatus(t, s)
	if out.Checks[0].Log != nil {
		t.Fatalf("passing check has a log %q, want none", *out.Checks[0].Log)
	}
	c := out.Checks[1]
	if c.State != "failure" || c.Log == nil {
		t.Fatalf("failing check = %+v, want failure with a log", c)
	}
	got := strings.Split(*c.Log, "\n")
	if len(got) != 60 || got[0] != lines[len(lines)-60] || got[59] != "make: *** [test] Error 1" {
		t.Fatalf("log has %d lines (first %q), want the last 60 lines of the failed step's log", len(got), got[0])
	}
	if strings.Contains(*c.Log, "should not appear") || len(*c.Log) > 4096 {
		t.Fatalf("log = %q, want only the failed step's lines within 4096 bytes", *c.Log)
	}
}

func TestBbStatusLeavesOutMillsOwnStatuses(t *testing.T) {
	bbRequireTools(t)
	mergeOrder := bbStatus("SUCCESSFUL", "mill-merge-order", "mill/merge-order", "https://bitbucket.example/pr/1", "")
	for _, tc := range []struct {
		name     string
		statuses []map[string]any
		want     string
		checks   int
	}{
		{"only mill's status is none", []map[string]any{mergeOrder}, "none", 0},
		{"mill's key alone is left out", []map[string]any{bbStatus("SUCCESSFUL", "mill-merge-order", "", "", "")}, "none", 0},
		{"mill's name alone is left out", []map[string]any{bbStatus("SUCCESSFUL", "other", "mill/merge-order", "", "")}, "none", 0},
		{"a running build is pending", []map[string]any{mergeOrder, bbStatus("INPROGRESS", "unit", "Unit", "", "")}, "pending", 1},
		{"a passed build is success", []map[string]any{mergeOrder, bbStatus("SUCCESSFUL", "unit", "Unit", "", "")}, "success", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			s.bbLocked(func() { s.statuses[bbHeadSHA] = tc.statuses })
			out := bbRunStatus(t, s)
			if out.State != tc.want || out.Checks == nil || len(out.Checks) != tc.checks {
				t.Fatalf("status = %+v, want state %s with %d checks", out, tc.want, tc.checks)
			}
			if len(out.Checks) == 1 && out.Checks[0].Name != "Unit" {
				t.Fatalf("checks = %+v, want only Unit", out.Checks)
			}
		})
	}
}

func TestBbStatusLogShowsTheLinesAroundEachFailure(t *testing.T) {
	bbRequireTools(t)
	checkFailureLogs(t, func(t *testing.T, log string) string {
		s := bbNewServer(t, "acme", "widgets")
		s.bbLocked(func() {
			s.statuses[bbHeadSHA] = []map[string]any{
				bbStatus("FAILED", "unit", "Unit tests", "https://bitbucket.example/acme/widgets/pipelines/results/42", "failed"),
			}
			s.pipelines = map[string]bbPipeline{"42": {
				uuid:  "{p-42}",
				steps: []map[string]any{bbFailedStep("{s-fail}", "FAILED")},
				logs:  map[string]string{"{s-fail}": log},
			}}
		})
		out := bbRunStatus(t, s)
		if len(out.Checks) != 1 || out.Checks[0].Log == nil {
			t.Fatalf("checks = %+v, want one with a log", out.Checks)
		}
		return *out.Checks[0].Log
	})
}

func TestBbStatusFailedStepLogFetchKeepsCheckWithoutLog(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.statuses[bbHeadSHA] = []map[string]any{
			bbStatus("FAILED", "unit", "Unit tests", "https://bitbucket.example/acme/widgets/pipelines/results/42", "failed"),
		}
		s.pipelines = map[string]bbPipeline{"42": {uuid: "{p-42}", steps: []map[string]any{bbFailedStep("{s-fail}", "FAILED")}}}
	})
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "status"}), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0 when the step log fetch fails\nstderr: %s", res.Code, res.Stderr)
	}
	var out bbStatusOut
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, res.Stdout)
	}
	if out.State != "failure" || len(out.Checks) != 1 || out.Checks[0].Log != nil || out.Checks[0].Summary == nil {
		t.Fatalf("status = %+v, want the failing check with its summary and no log", out)
	}
	if !strings.Contains(res.Stderr, "could not read the step logs of pipeline 42") {
		t.Fatalf("stderr = %q, want a warning about the log", res.Stderr)
	}
}

// bbcFixtureServer is a fake Bitbucket API where Alice is authenticated and PR 42 holds the
// comments of the fixtures.
func bbcFixtureServer(t *testing.T) *bbServer {
	t.Helper()
	s := bbNewServer(t, "acme", "widgets")
	var user map[string]any
	var comments []map[string]any
	embeddedFixture(t, "bitbucket", "user.json", &user)
	embeddedFixture(t, "bitbucket", "comments.json", &comments)
	s.bbLocked(func() {
		s.bbcUser = user
		s.bbcComments = map[int][]map[string]any{42: comments}
	})
	return s
}

// bbcComment is one comment of the mill/pr-comments@1 document.
type bbcComment struct {
	ID        string `json:"id"`
	Author    string `json:"author"`
	CreatedAt string `json:"created_at"`
	URL       string `json:"url"`
	Path      string `json:"path,omitempty"`
	Line      int    `json:"line,omitempty"`
	Body      string `json:"body"`
	Confirmed bool   `json:"confirmed"`
}

// bbcDoc is the mill/pr-comments@1 document.
type bbcDoc struct {
	Schema   string        `json:"schema"`
	Comments *[]bbcComment `json:"comments"`
}

// bbcRun runs a pr-comments query with extra fields and decodes the answer.
func bbcRun(t *testing.T, s *bbServer, extra map[string]any) bbcDoc {
	t.Helper()
	res := bbRunHook(t, t.TempDir(), bbQuery(t, "pr-comments", extra), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}
	var doc bbcDoc
	decodeOne(t, res.Stdout, &doc)
	if doc.Schema != "mill/pr-comments@1" {
		t.Fatalf("schema = %q, want mill/pr-comments@1", doc.Schema)
	}
	if doc.Comments == nil {
		t.Fatalf("comments missing from the answer:\n%s", res.Stdout)
	}
	return doc
}

// bbcByID indexes comments by id.
func bbcByID(comments []bbcComment) map[string]bbcComment {
	out := map[string]bbcComment{}
	for _, c := range comments {
		out[c.ID] = c
	}
	return out
}

func TestBitbucketPRCommentsListsFixtureCommentsWithInlinePathAndLine(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	got := bbcRun(t, s, map[string]any{"pr": 42})
	var want bbcDoc
	embeddedFixture(t, "bitbucket", "want.json", &want)
	if !slices.Equal(*got.Comments, *want.Comments) {
		t.Fatalf("comments:\n got  %+v\n want %+v", *got.Comments, *want.Comments)
	}
	var raw []map[string]any
	embeddedFixture(t, "bitbucket", "comments.json", &raw)
	inline := map[string]bool{}
	for _, c := range raw {
		inline[fmt.Sprint(c["id"])] = c["inline"] != nil
	}
	for _, c := range *got.Comments {
		if inline[c.ID] != (c.Path != "") || inline[c.ID] != (c.Line != 0) {
			t.Errorf("comment %s: path %q line %d, want path and line only on code comments", c.ID, c.Path, c.Line)
		}
	}
}

func TestBitbucketPRCommentsMillFixReplyByMeConfirmsParentAndIsHidden(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	byID := bbcByID(*bbcRun(t, s, map[string]any{"pr": 42}).Comments)
	for _, id := range []string{"301", "303"} {
		if c, ok := byID[id]; !ok || !c.Confirmed {
			t.Errorf("%s has a /mill fix reply by the authenticated user: want listed and confirmed, got %+v", id, c)
		}
	}
	for _, id := range []string{"302", "304"} {
		if _, ok := byID[id]; ok {
			t.Errorf("%s is a /mill fix reply by the authenticated user: want it left out", id)
		}
	}
	// A /mill fix reply by someone else neither confirms nor hides.
	if c, ok := byID["306"]; !ok || byID["305"].Confirmed {
		t.Errorf("306 is a /mill fix reply by someone else: want it listed and 305 unconfirmed, got %+v", c)
	}
	// A /mill fix comment of mine that replies to nothing confirms nothing and is listed.
	if c, ok := byID["311"]; !ok || c.Author != "Alice Example" {
		t.Errorf("311 is an ordinary top-level comment by the authenticated user: want it listed, got %+v", c)
	}
	if c, ok := byID["307"]; !ok || c.Confirmed {
		t.Errorf("307 is an ordinary comment by the authenticated user: want listed and unconfirmed, got %+v", c)
	}
}

func TestBitbucketPRCommentsSkipsDeletedComments(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	byID := bbcByID(*bbcRun(t, s, map[string]any{"pr": 42}).Comments)
	for _, id := range []string{"308", "310"} {
		if _, ok := byID[id]; ok {
			t.Errorf("%s is deleted: want it left out", id)
		}
	}
	// 310 is a deleted /mill fix reply by the authenticated user: it confirms nothing.
	if byID["309"].Confirmed {
		t.Errorf("309 is only confirmed by a deleted reply: want unconfirmed")
	}
}

func TestBitbucketPRCommentsReadsEveryPage(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	me := map[string]any{"uuid": "{me}", "display_name": "Me"}
	var comments []map[string]any
	for i := 1; i <= 25; i++ {
		comments = append(comments, map[string]any{"id": 500 + i, "user": map[string]any{"uuid": "{bob}", "display_name": "Bob"},
			"created_on": fmt.Sprintf("2026-12-01T10:%02d:00Z", i), "content": map[string]any{"raw": fmt.Sprintf("comment %d", i)},
			"links": map[string]any{"html": map[string]any{"href": fmt.Sprintf("https://bitbucket.example/c%d", i)}}})
	}
	// The confirming reply is on the last page.
	comments = append(comments, map[string]any{"id": 600, "user": me, "parent": map[string]any{"id": 501},
		"created_on": "2026-12-01T11:00:00Z", "content": map[string]any{"raw": "/mill fix"}})
	s.bbLocked(func() {
		s.bbcUser = me
		s.bbcComments = map[int][]map[string]any{7: comments}
		s.pageSize = 10
	})
	got := *bbcRun(t, s, map[string]any{"pr": 7}).Comments
	if len(got) != 25 {
		t.Fatalf("got %d comments, want all 25 from the three pages", len(got))
	}
	byID := bbcByID(got)
	if _, ok := byID["525"]; !ok {
		t.Errorf("525 from the last page is missing")
	}
	if !byID["501"].Confirmed {
		t.Errorf("501 has a /mill fix reply by the authenticated user on the last page: want confirmed")
	}
}

func TestBitbucketPRCommentsFindsOpenPROfBranch(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	s.bbLocked(func() { s.open["mill/g1/a"] = 42 })
	got := bbcRun(t, s, map[string]any{"branch": "mill/g1/a"})
	var want bbcDoc
	embeddedFixture(t, "bitbucket", "want.json", &want)
	if !slices.Equal(*got.Comments, *want.Comments) {
		t.Fatalf("comments:\n got  %+v\n want %+v", *got.Comments, *want.Comments)
	}
}

func TestBitbucketPRCommentsBranchWithoutPRPrintsEmptyList(t *testing.T) {
	bbRequireTools(t)
	s := bbcFixtureServer(t)
	res := bbRunHook(t, t.TempDir(), bbQuery(t, "pr-comments", map[string]any{"branch": "mill/g1/none"}), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	if got := strings.Join(strings.Fields(res.Stdout), ""); got != `{"schema":"mill/pr-comments@1","comments":[]}` {
		t.Fatalf("stdout = %q, want an empty mill/pr-comments@1", res.Stdout)
	}
}

// hmpBbStackedInput is an update of a task stacked on the open review of g1/parent: base_branch is
// the parent's review branch and repo_base_branch the repository's base.
func hmpBbStackedInput(t *testing.T) string {
	t.Helper()
	return bbInput(t, map[string]any{
		"event": "update", "base_branch": "review/g1/parent", "repo_base_branch": "main",
		"parent_task_id": "g1/parent", "parent_review_branch": "review/g1/parent",
		"merge_first": []map[string]any{{"task_id": "g1/parent", "review_branch": "review/g1/parent", "pr_url": "", "pr_number": 7, "landed": false}},
	})
}

func TestBitbucketUpdateOpensNoPRWhenNewestWasMergedIntoBase(t *testing.T) {
	bbRequireTools(t)
	plain := bbInput(t, map[string]any{"event": "update"})
	mergeFirst := bbInput(t, map[string]any{"event": "update",
		"merge_first": []map[string]any{{"task_id": "g1/parent", "review_branch": "review/g1/parent", "pr_url": "", "pr_number": 7, "landed": true}}})
	for name, in := range map[string]string{"plain": plain, "merge first": mergeFirst, "stacked": hmpBbStackedInput(t)} {
		s := bbNewServer(t, "acme", "widgets")
		s.prs = []map[string]any{bbPR(5, "MERGED", "mill/g1/feature", "main"), bbPR(3, "DECLINED", "mill/g1/feature", "main"), bbPR(9, "DECLINED", "mill/g1/other", "main")}
		res := bbRunHook(t, t.TempDir(), in, bbEnv(s)...)
		bbExpectSuccess(t, res, "pull request #5 of mill/g1/feature was already merged into main; no new pull request opened")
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

func TestBitbucketUpdateOpensPRWhenNewestWasNotMergedIntoBase(t *testing.T) {
	bbRequireTools(t)
	plain := bbInput(t, map[string]any{"event": "update"})
	for _, c := range []struct {
		name, in, base string
		prs            []map[string]any
	}{
		{"none", plain, "main", nil},
		{"closed unmerged", plain, "main", []map[string]any{bbPR(6, "SUPERSEDED", "mill/g1/feature", "main")}},
		{"closed after a merged one", plain, "main", []map[string]any{bbPR(5, "MERGED", "mill/g1/feature", "main"), bbPR(6, "SUPERSEDED", "mill/g1/feature", "main")}},
		{"merged into another branch", plain, "main", []map[string]any{bbPR(5, "MERGED", "mill/g1/feature", "review/g1/parent")}},
		{"merged into the parent's review branch", hmpBbStackedInput(t), "review/g1/parent", []map[string]any{bbPR(5, "MERGED", "mill/g1/feature", "review/g1/parent")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			s.prs = c.prs
			res := bbRunHook(t, t.TempDir(), c.in, bbEnv(s)...)
			if res.Code != 0 || !strings.Contains(res.Stdout, "https://") {
				t.Fatalf("exit %d, stdout %q, want the new PR's URL; stderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			if n := s.bbOpen()["mill/g1/feature"]; n == 0 {
				t.Fatalf("no pull request was opened: %+v", s.recorded())
			}
			for _, r := range s.bbOnly("POST") {
				if strings.HasSuffix(r.Path, "/pullrequests") && bbDig(r.Body, "destination", "branch", "name") != c.base {
					t.Errorf("new PR targets %v, want %s", bbDig(r.Body, "destination", "branch", "name"), c.base)
				}
			}
		})
	}
}

func TestBitbucketPublishOpensPRAfterMergedOne(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.prs = []map[string]any{bbPR(5, "MERGED", "mill/g1/feature", "main")}
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), bbEnv(s)...)
	if res.Code != 0 || s.bbOpen()["mill/g1/feature"] == 0 {
		t.Fatalf("exit %d, no PR opened on publish; stdout %q, stderr %q", res.Code, res.Stdout, res.Stderr)
	}
	for _, r := range s.bbOnly("GET") {
		if strings.Contains(r.Q, "MERGED") {
			t.Errorf("publish looked up merged pull requests: %s?%s", r.Path, r.Q)
		}
	}
}

func TestBitbucketUpdateFailsWhenMergedLookupFails(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.hmpLookupStatus = http.StatusInternalServerError
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "update"}), bbEnv(s)...)
	if res.Code == 0 || res.Stdout != "" || !strings.Contains(res.Stderr, "500") {
		t.Fatalf("exit %d, stdout %q, stderr %q, want the HTTP error", res.Code, res.Stdout, res.Stderr)
	}
	if posts := s.bbOnly("POST"); len(posts) != 0 {
		t.Errorf("posts = %+v, want none", posts)
	}
}

func TestBitbucketHookReadyPutsDraftFalse(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	in := bbInput(t, map[string]any{"event": "ready"})
	bbExpectSuccess(t, bbRunHook(t, t.TempDir(), in, bbEnv(s)...), s.html(7))
	puts := s.bbOnly(http.MethodPut)
	if len(puts) != 1 || puts[0].Path != "/repositories/acme/widgets/pullrequests/7" {
		t.Fatalf("PUTs = %+v, want one to /repositories/acme/widgets/pullrequests/7", puts)
	}
	if d, ok := puts[0].Body["draft"]; !ok || d != false {
		t.Fatalf("PUT body = %v, want draft false", puts[0].Body)
	}
	if posts := s.bbOnly(http.MethodPost); len(posts) != 0 {
		t.Fatalf("POSTs = %+v, want none", posts)
	}
}

func TestBitbucketHookReadyWithoutPRFails(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "ready"}), bbEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure when the branch has no PR\nstdout: %s", res.Stdout)
	}
	for _, want := range []string{"bitbucket hook:", "no open pull request", "mill/g1/feature"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
	if puts := s.bbOnly(http.MethodPut); len(puts) != 0 {
		t.Fatalf("PUTs = %+v, want none", puts)
	}
}

func TestBitbucketHookStalePostsFailedMergeOrderStatus(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "stale"}), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0\nstderr: %s", res.Code, res.Stderr)
	}
	got := s.bbBuildStatuses(bbHeadSHA)
	if len(got) != 1 {
		t.Fatalf("build statuses = %v, want one", got)
	}
	want := map[string]any{"key": "mill-merge-order", "name": "mill/merge-order", "state": "FAILED",
		"description": "stale base: wait for mill to re-publish", "url": s.html(7)}
	for k, v := range want {
		if got[0][k] != v {
			t.Errorf("status %s = %v, want %v (body %v)", k, got[0][k], v, got[0])
		}
	}
	if puts := s.bbOnly(http.MethodPut); len(puts) != 0 {
		t.Fatalf("PUTs = %+v, want none", puts)
	}
}

func TestBitbucketHookStaleWarnsWhenStatusRefused(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.buildStatusStatus = http.StatusForbidden })
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "stale"}), bbEnv(s)...)
	if res.Code != 0 {
		t.Fatalf("exit %d, want 0 when Bitbucket refuses the status\nstderr: %s", res.Code, res.Stderr)
	}
	if got := s.bbBuildStatuses(bbHeadSHA); len(got) != 1 || got[0]["state"] != "FAILED" {
		t.Fatalf("build statuses = %v, want one FAILED", got)
	}
	for _, want := range []string{"bitbucket hook: warning:", "mill/merge-order", bbHeadSHA, "403", "Repositories: Write"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
}

// bbPipelineRuns returns the recorded POSTs that start a pipeline.
func (s *bbServer) bbPipelineRuns() []bbRequest {
	var out []bbRequest
	for _, r := range s.bbOnly(http.MethodPost) {
		if r.Path == "/repositories/acme/widgets/pipelines/" {
			out = append(out, r)
		}
	}
	return out
}

func TestBitbucketHookRerunStartsPipelineForHeadCommit(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "rerun"}), bbEnv(s)...)
	bbExpectSuccess(t, res, s.html(7))
	runs := s.bbPipelineRuns()
	if len(runs) != 1 {
		t.Fatalf("pipeline POSTs = %+v, want one", runs)
	}
	target := runs[0].Body["target"]
	if got := bbDig(target, "commit", "hash"); got != "0123456789abcdef0123456789abcdef01234567" {
		t.Errorf("target commit = %v, want the head commit (body %v)", got, runs[0].Body)
	}
	if bbDig(target, "type") != "pipeline_ref_target" || bbDig(target, "ref_type") != "branch" ||
		bbDig(target, "ref_name") != "mill/g1/feature" {
		t.Errorf("target = %v, want a pipeline_ref_target on branch mill/g1/feature", target)
	}
}

func TestBitbucketHookRerunEventFromEnvironment(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() { s.open["mill/g1/feature"] = 7 })
	res := bbRunHook(t, t.TempDir(), bbInput(t, nil), append(bbEnv(s), "MILL_HOOK_EVENT=rerun")...)
	bbExpectSuccess(t, res, s.html(7))
	if runs := s.bbPipelineRuns(); len(runs) != 1 {
		t.Fatalf("pipeline POSTs = %+v, want one", runs)
	}
}

func TestBitbucketHookRerunFailsOnAPIError(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	s.bbLocked(func() {
		s.open["mill/g1/feature"] = 7
		s.pipelineRunStatus = http.StatusForbidden
	})
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "rerun"}), bbEnv(s)...)
	if res.Code == 0 {
		t.Fatalf("exit 0, want a failure when Bitbucket refuses the pipeline\nstdout: %s", res.Stdout)
	}
	for _, want := range []string{"bitbucket hook:", "re-running CI failed", "403", "Pipelines is not enabled", "Pipelines: Write"} {
		if !strings.Contains(res.Stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", res.Stderr, want)
		}
	}
	if strings.TrimSpace(res.Stdout) != "" {
		t.Errorf("stdout = %q, want no PR URL on failure", res.Stdout)
	}
}

// bbForgeFixture is testdata/bitbucket/<dir>: pr.json is the pull request, diffstat.json the
// values of its diffstat.
func bbForgeFixture(t *testing.T, dir string) (pr map[string]any, diffstat []map[string]any) {
	t.Helper()
	for file, v := range map[string]any{"pr.json": &pr, "diffstat.json": &diffstat} {
		data, err := os.ReadFile(filepath.Join("testdata", "bitbucket", dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, v); err != nil {
			t.Fatalf("decode fixture %s/%s: %v", dir, file, err)
		}
	}
	return pr, diffstat
}

func TestBitbucketStatusReportsDraftAndMergeableOfOpenPR(t *testing.T) {
	bbRequireTools(t)
	for _, tc := range []struct {
		dir       string
		draft     *bool
		mergeable string
	}{
		{"draft", new(true), "mergeable"},
		{"ready", new(false), "mergeable"},
		{"conflicting", new(false), "conflicting"},
		{"no-draft-field", nil, "mergeable"},
	} {
		t.Run(tc.dir, func(t *testing.T) {
			s := bbNewServer(t, "acme", "widgets")
			prDoc, diffstat := bbForgeFixture(t, tc.dir)
			s.bbLocked(func() {
				s.open["mill/g1/feature"] = 7
				s.prDetail = map[int]map[string]any{7: prDoc}
				s.diffstat = map[int][]map[string]any{7: diffstat}
			})
			res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "status"}), bbEnv(s)...)
			if res.Code != 0 {
				t.Fatalf("exit %d, want 0\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
			}
			st, err := hook.ParseStatus([]byte(res.Stdout))
			if err != nil {
				t.Fatalf("stdout is not a valid status document: %v\n%s", err, res.Stdout)
			}
			draft, known := st.DraftKnown()
			if tc.draft == nil && known || tc.draft != nil && (!known || draft != *tc.draft) {
				t.Fatalf("draft = %v (known %t), want %v\n%s", draft, known, tc.draft, res.Stdout)
			}
			if st.Mergeable != tc.mergeable {
				t.Fatalf("mergeable = %q, want %q\n%s", st.Mergeable, tc.mergeable, res.Stdout)
			}
		})
	}
}

func TestBitbucketStatusWithoutPRLeavesOutDraftAndMergeable(t *testing.T) {
	bbRequireTools(t)
	s := bbNewServer(t, "acme", "widgets")
	res := bbRunHook(t, t.TempDir(), bbInput(t, map[string]any{"event": "status"}), bbEnv(s)...)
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
