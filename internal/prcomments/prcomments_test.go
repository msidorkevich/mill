package prcomments_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prcomments"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

const prcPollInterval = 2 * time.Minute

type prcPollEnv struct {
	t       *testing.T
	root    string
	scripts string // one <branch with / as _>.json per review branch: what the hook prints
	calls   string // the hook appends each branch it is asked about
	s       *store.Store
	cfg     config.Config
	now     time.Time
	out     bytes.Buffer
	errOut  bytes.Buffer
}

func prcPollGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func prcPollCommit(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	prcPollGit(t, dir, "add", name)
	prcPollGit(t, dir, "commit", "-q", "-m", "add "+name)
	return prcPollGit(t, dir, "rev-parse", "HEAD")
}

// prcommentsTmpl is the repository the setup starts from: work repository root on main with one
// commit, pushed to the bare remote.git that is its origin.
var prcommentsTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("README\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "README"},
		{"commit", "-q", "-m", "add README"},
		{"init", "-q", "--bare", bare},
		{"remote", "add", "origin", bare},
		{"push", "-q", "origin", "main"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

// prcPollSetup makes a repo with a bare remote and goal g1 with published tasks a and b, and a
// status hook that records the branch of each pr-comments query and prints the branch's
// scripted document (failing when there is none).
func prcPollSetup(t *testing.T) *prcPollEnv {
	t.Helper()
	ctx := context.Background()
	e := &prcPollEnv{t: t, scripts: t.TempDir(), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	e.calls = filepath.Join(e.scripts, "calls")
	repos := prcommentsTmpl.Copy(t)
	e.root = filepath.Join(t.TempDir(), "root") // unresolved, as t.TempDir returns it
	if err := os.Rename(filepath.Join(repos, "root"), e.root); err != nil {
		t.Fatal(err)
	}
	base := prcPollGit(t, e.root, "rev-parse", "HEAD")

	paths := project.PathsAt(e.root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: e.clock})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e.s = s
	var specs []taskspec.Spec
	for _, id := range []string{"a", "b"} {
		specs = append(specs, taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"})
	}
	pl := plan.Plan{Goal: "prc", Tasks: specs}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "prc", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e.cfg = config.Default()
	e.cfg.CheckCmd = "true"
	e.cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	e.cfg.StatusInterval = config.Duration{Duration: prcPollInterval}
	for _, id := range []string{"a", "b"} {
		taskID := "g1/" + id
		wt := filepath.Join(t.TempDir(), id)
		prcPollGit(t, e.root, "worktree", "add", "-q", "-b", "mill/"+taskID, wt, base)
		head := prcPollCommit(t, wt, id+".txt")
		if err := s.SaveBranch(ctx, store.Branch{TaskID: taskID, Name: "mill/" + taskID, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AppendEvent(ctx, "task-verdict", "", taskID, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, taskID, store.TaskVerified)
		if _, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: e.cfg, Paths: paths, TaskID: taskID}); err != nil {
			t.Fatal(err)
		}
	}
	e.cfg.Status = `br=$(sed -n 's/.*"branch":"\([^"]*\)".*/\1/p'); echo "$br" >> '` + e.calls + `'; ` +
		`f='` + e.scripts + `'/$(echo "$br" | tr / _).json; cat "$f" || { echo "no script for $br" >&2; exit 4; }`
	return e
}

func (e *prcPollEnv) clock() time.Time { return e.now }

func (e *prcPollEnv) advance(d time.Duration) { e.now = e.now.Add(d) }

// prcPollBranch is the review branch of taskID.
func (e *prcPollEnv) prcPollBranch(taskID string) string {
	e.t.Helper()
	br, err := e.s.GetBranch(context.Background(), taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	if br.PublishedRef == "" {
		e.t.Fatalf("%s has no review branch", taskID)
	}
	return br.PublishedRef
}

// prcPollScript sets the comments the hook reports for taskID; nil removes the script so the
// hook fails.
func (e *prcPollEnv) prcPollScript(taskID string, comments []hook.PRComment) {
	e.t.Helper()
	path := filepath.Join(e.scripts, strings.ReplaceAll(e.prcPollBranch(taskID), "/", "_")+".json")
	if comments == nil {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			e.t.Fatal(err)
		}
		return
	}
	b, err := json.Marshal(hook.PRCommentsDocument{Schema: hook.PRCommentsSchema, Comments: comments})
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

// prcPoll runs Poll and returns the branches the hook was asked about, in order.
func (e *prcPollEnv) prcPoll() []string {
	e.t.Helper()
	if err := os.Remove(e.calls); err != nil && !os.IsNotExist(err) {
		e.t.Fatal(err)
	}
	e.out.Reset()
	e.errOut.Reset()
	if _, err := prcomments.Poll(context.Background(), prcomments.Options{
		Store: e.s, Cfg: e.cfg, Root: e.root, Out: &e.out, Stderr: &e.errOut, Now: e.clock,
	}); err != nil {
		e.t.Fatal(err)
	}
	b, err := os.ReadFile(e.calls)
	if err != nil && !os.IsNotExist(err) {
		e.t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func (e *prcPollEnv) prcPollStatus(taskID string) string {
	e.t.Helper()
	tk, err := e.s.GetTask(context.Background(), taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	return tk.Status
}

func (e *prcPollEnv) prcPollComments(taskID string) map[string]store.PRComment {
	e.t.Helper()
	list, err := e.s.ListPRComments(context.Background(), taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	m := map[string]store.PRComment{}
	for _, c := range list {
		m[c.ID] = c
	}
	return m
}

// prcPollEvents returns the data of taskID's events of kind (goal events when taskID is "").
func (e *prcPollEnv) prcPollEvents(kind, taskID string) []map[string]any {
	e.t.Helper()
	evs, err := e.s.Events(context.Background(), 0, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != kind || ev.TaskID != taskID {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func prcPollComment(id string, confirmed bool) hook.PRComment {
	return hook.PRComment{ID: id, Author: "rev", CreatedAt: "2026-12-01T11:00:00Z", URL: "https://example.test/c/" + id,
		Path: "a.txt", Line: 1, Body: "fix " + id, Confirmed: confirmed}
}

func TestPollStoresUnconfirmedCommentsAsNewAndKeepsTaskPublished(t *testing.T) {
	e := prcPollSetup(t)
	e.prcPollScript("g1/a", []hook.PRComment{prcPollComment("c1", false), prcPollComment("c2", false)})
	e.prcPollScript("g1/b", []hook.PRComment{})

	if calls := e.prcPoll(); len(calls) != 2 {
		t.Fatalf("hook calls = %v, want both review branches", calls)
	}
	got := e.prcPollComments("g1/a")
	if len(got) != 2 || got["c1"].State != store.PRCommentNew || got["c2"].State != store.PRCommentNew {
		t.Fatalf("comments = %+v, want c1 and c2 new", got)
	}
	if st := e.prcPollStatus("g1/a"); st != store.TaskPublished {
		t.Fatalf("g1/a is %s, want published", st)
	}
	if e.out.Len() != 0 || e.errOut.Len() != 0 {
		t.Fatalf("out = %q, stderr = %q; want nothing printed", e.out.String(), e.errOut.String())
	}
	if sent := e.prcPollEvents("pr-comments-sent", "g1/a"); len(sent) != 0 {
		t.Fatalf("pr-comments-sent = %v, want none", sent)
	}
}

func TestPollSendsBackForgeConfirmedCommentOnce(t *testing.T) {
	e := prcPollSetup(t)
	e.prcPollScript("g1/a", []hook.PRComment{prcPollComment("c1", false)})
	e.prcPollScript("g1/b", []hook.PRComment{})
	e.prcPoll()
	if st := e.prcPollStatus("g1/a"); st != store.TaskPublished {
		t.Fatalf("g1/a is %s after an unconfirmed comment, want published", st)
	}

	e.prcPollScript("g1/a", []hook.PRComment{prcPollComment("c1", true)})
	e.advance(prcPollInterval)
	e.prcPoll()
	if want := "g1/a: sent back with 1 confirmed PR comment(s)\n"; e.out.String() != want {
		t.Fatalf("out = %q, want %q (stderr %q)", e.out.String(), want, e.errOut.String())
	}
	if st := e.prcPollStatus("g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a is %s, want pending", st)
	}
	if c := e.prcPollComments("g1/a")["c1"]; c.State != store.PRCommentSent {
		t.Fatalf("c1 is %s, want sent", c.State)
	}
	sent := e.prcPollEvents("pr-comments-sent", "g1/a")
	if len(sent) != 1 || sent[0]["origin"] != store.OpOriginForge {
		t.Fatalf("pr-comments-sent = %v, want one with origin forge", sent)
	}

	e.advance(prcPollInterval)
	e.prcPoll()
	if e.out.Len() != 0 {
		t.Fatalf("a later pass printed %q, want nothing", e.out.String())
	}
	if sent := e.prcPollEvents("pr-comments-sent", "g1/a"); len(sent) != 1 {
		t.Fatalf("pr-comments-sent after a later pass = %v, want still one", sent)
	}
}

func TestPollSendsBackCommentsConfirmedInMill(t *testing.T) {
	e := prcPollSetup(t)
	e.prcPollScript("g1/a", []hook.PRComment{prcPollComment("c1", false), prcPollComment("c2", false)})
	e.prcPollScript("g1/b", []hook.PRComment{})
	e.prcPoll()
	if err := e.s.ConfirmPRComments(context.Background(), "g1/a", []string{"c2"}, store.OpOriginCLI); err != nil {
		t.Fatal(err)
	}

	if calls := e.prcPoll(); len(calls) != 0 {
		t.Fatalf("hook calls = %v, want none before the interval", calls)
	}
	if want := "g1/a: sent back with 1 confirmed PR comment(s)\n"; e.out.String() != want {
		t.Fatalf("out = %q, want %q (stderr %q)", e.out.String(), want, e.errOut.String())
	}
	if st := e.prcPollStatus("g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a is %s, want pending", st)
	}
	got := e.prcPollComments("g1/a")
	if got["c1"].State != store.PRCommentNew || got["c2"].State != store.PRCommentSent {
		t.Fatalf("comments = %+v, want c1 new and c2 sent", got)
	}
	sent := e.prcPollEvents("pr-comments-sent", "g1/a")
	if len(sent) != 1 || sent[0]["origin"] != store.OpOriginCLI {
		t.Fatalf("pr-comments-sent = %v, want one with origin cli", sent)
	}
	if st := e.prcPollStatus("g1/b"); st != store.TaskPublished {
		t.Fatalf("g1/b is %s, want published", st)
	}
}

func TestPollReportsUnsupportedHookOnce(t *testing.T) {
	e := prcPollSetup(t)
	e.cfg.Status = "exit 64"
	e.prcPoll()
	if got := strings.Count(e.out.String(), "does not answer pr-comments"); got != 1 {
		t.Fatalf("out = %q, want the unsupported hook reported once", e.out.String())
	}
	if ev := e.prcPollEvents("pr-comments-unsupported", ""); len(ev) != 1 || ev[0]["command"] != "exit 64" {
		t.Fatalf("pr-comments-unsupported = %v, want one for exit 64", ev)
	}

	e.advance(prcPollInterval)
	e.prcPoll()
	if e.out.Len() != 0 || e.errOut.Len() != 0 {
		t.Fatalf("second pass: out = %q, stderr = %q; want nothing", e.out.String(), e.errOut.String())
	}
	if ev := e.prcPollEvents("pr-comments-unsupported", ""); len(ev) != 1 {
		t.Fatalf("pr-comments-unsupported after the second pass = %v, want still one", ev)
	}

	e.cfg.Status = "exit 64 # another command"
	e.prcPoll()
	if got := strings.Count(e.out.String(), "does not answer pr-comments"); got != 1 {
		t.Fatalf("out after the command changed = %q, want it reported again once", e.out.String())
	}
}

func TestPollSkipsTasksNotDue(t *testing.T) {
	e := prcPollSetup(t)
	e.prcPollScript("g1/a", []hook.PRComment{})
	e.prcPollScript("g1/b", []hook.PRComment{prcPollComment("c1", false)})
	if calls := e.prcPoll(); len(calls) != 2 {
		t.Fatalf("first pass hook calls = %v, want both", calls)
	}

	e.advance(prcPollInterval - time.Second)
	if calls := e.prcPoll(); len(calls) != 0 {
		t.Fatalf("hook calls before the interval = %v, want none", calls)
	}

	e.advance(time.Second)
	calls := e.prcPoll()
	if want := []string{e.prcPollBranch("g1/a"), e.prcPollBranch("g1/b")}; strings.Join(calls, " ") != strings.Join(want, " ") {
		t.Fatalf("hook calls at the interval = %v, want %v", calls, want)
	}
}

func TestPollReportsFailingHookAndGoesOn(t *testing.T) {
	e := prcPollSetup(t)
	e.prcPollScript("g1/b", []hook.PRComment{prcPollComment("c1", false)})

	if calls := e.prcPoll(); len(calls) != 2 {
		t.Fatalf("hook calls = %v, want both tasks queried", calls)
	}
	if !strings.Contains(e.errOut.String(), "g1/a") {
		t.Fatalf("stderr = %q, want the failure of g1/a", e.errOut.String())
	}
	if got := e.prcPollComments("g1/b"); got["c1"].State != store.PRCommentNew {
		t.Fatalf("g1/b comments = %+v, want c1 new", got)
	}
	if st := e.prcPollStatus("g1/a"); st != store.TaskPublished {
		t.Fatalf("g1/a is %s, want published", st)
	}
}

func TestPollSendsBackConfirmedCommentOfCIGreenTask(t *testing.T) {
	e := prcPollSetup(t)
	storetest.SetStatus(t, e.s, "g1/a", store.TaskCIGreen)
	e.prcPollScript("g1/a", []hook.PRComment{prcPollComment("c1", true)})
	e.prcPollScript("g1/b", []hook.PRComment{})
	branch := e.prcPollBranch("g1/a")
	if calls := e.prcPoll(); !slices.Contains(calls, branch) {
		t.Fatalf("hook calls = %v, want one for %s", calls, branch)
	}
	if want := "g1/a: sent back with 1 confirmed PR comment(s)\n"; e.out.String() != want {
		t.Fatalf("out = %q, want %q (stderr %q)", e.out.String(), want, e.errOut.String())
	}
	if st := e.prcPollStatus("g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a is %s, want pending", st)
	}
	if c := e.prcPollComments("g1/a")["c1"]; c.State != store.PRCommentSent {
		t.Fatalf("c1 is %s, want sent", c.State)
	}
}
