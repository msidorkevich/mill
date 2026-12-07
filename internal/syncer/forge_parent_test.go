package syncer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// fpForge makes the status hook of e a fake forge that answers pr-state "merged" for the
// review branch of p and "none" for any other branch. With merge set, the first query for p
// first merges review/<p> into main on the remote: the forge merged it after the sync fetched,
// so mill has not landed it. It returns the file each query is appended to.
func fpForge(t *testing.T, e *smEnv, merge bool) string {
	t.Helper()
	dir := t.TempDir()
	queries, marker := filepath.Join(dir, "queries"), filepath.Join(dir, "merged")
	act := ":"
	if merge {
		act = "if [ ! -e '" + marker + "' ]; then\n  touch '" + marker + "'\n  ( cd '" + e.forge + "'\n" + mpMergeParent(e) + "\n  ) >&2\nfi"
	}
	script := "set -e\nq=$(cat)\necho \"$q\" >> '" + queries + "'\n" +
		"case \"$q\" in\n  *'\"branch\":\"review/" + e.ids["p"] + "\"'*) ;;\n" +
		"  *) echo '{\"schema\":\"mill/pr-state@1\",\"number\":0,\"state\":\"none\",\"target\":\"\",\"url\":\"\"}'; exit 0 ;;\nesac\n" +
		act + "\n" +
		"echo '{\"schema\":\"mill/pr-state@1\",\"number\":7,\"state\":\"merged\",\"target\":\"main\",\"url\":\"https://forge.test/pull/7\"}'\n"
	path := filepath.Join(dir, "status.sh")
	if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.Status = "sh '" + path + "'"
	return queries
}

// fpAsked reports whether the fake forge was asked about the review branch of p.
func fpAsked(t *testing.T, e *smEnv, queries string) bool {
	t.Helper()
	raw, err := os.ReadFile(queries)
	if os.IsNotExist(err) {
		return false
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Contains(string(raw), `"branch":"review/`+e.ids["p"]+`"`)
}

// fpRepublishSetup is mpSetup with a gate that does nothing on the remote: the sync restacks
// the published child c onto p's new head and re-publishes it.
func fpRepublishSetup(t *testing.T) *mpEnv {
	t.Helper()
	return mpSetup(t, func(*smEnv) string { return ":" })
}

func TestForgeMergedParentLandedWhenSyncDrainsApprovedChild(t *testing.T) {
	t.Parallel()
	e := smSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	e.smPublish(t, "p")
	e.o.Cfg.CheckCmd = "true"
	e.o.Cfg.Publish = "manual"
	e.o.DrainQueue = true
	hookLog := filepath.Join(t.TempDir(), "hook.log")
	e.o.Cfg.OnPublish = "cat >> '" + hookLog + "'"
	if err := e.o.Store.ApproveTask(ctx, c, 0); err != nil {
		t.Fatal(err)
	}
	queries := fpForge(t, e, true)

	res, out := e.smSync(t)
	if !fpAsked(t, e, queries) {
		t.Errorf("the forge was not asked about review/%s\n%s", p, out)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskLanded {
		t.Fatalf("parent = %s, want landed\n%s", pt.Status, out)
	}
	found := false
	for _, l := range res.Landed {
		found = found || l.TaskID == p
	}
	if !found {
		t.Errorf("landed = %+v, want %s", res.Landed, p)
	}
	if len(res.Queue.Published) != 1 || res.Queue.Published[0].TaskID != c {
		t.Fatalf("queue = %+v (blocked %+v)\n%s", res.Queue, res.Blocked, out)
	}
	if ct, _ := e.o.Store.GetTask(ctx, c); ct.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published", ct.Status, ct.Reason)
	}
	main := git(t, e.bare, "rev-parse", "refs/heads/main")
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c+"^"); got != main {
		t.Errorf("review/%s sits on %s, want the remote main %s", c, got, main)
	}
	raw, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("the publish hook did not run for %s: %v\n%s", c, err, out)
	}
	if !strings.Contains(string(raw), `"base_branch":"main"`) || strings.Contains(string(raw), `"parent_task_id"`) {
		t.Errorf("publish hook document of %s does not target main:\n%s", c, raw)
	}
}

func TestForgeMergedParentLandedWhenSyncRepublishesChild(t *testing.T) {
	t.Parallel()
	e := fpRepublishSetup(t)
	queries := fpForge(t, e.smEnv, true)

	res, out := e.smSync(t)
	if !fpAsked(t, e.smEnv, queries) {
		t.Errorf("the forge was not asked about review/%s\n%s", e.ids["p"], out)
	}
	e.mpChildOnBase(t, res, out)
}

func TestForgeMergedParentClaimedElsewhereIsNotLandedAndChildWaits(t *testing.T) {
	t.Parallel()
	e := fpRepublishSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	fpForge(t, e.smEnv, true)
	before := git(t, e.bare, "rev-parse", "refs/heads/review/"+c)
	other := store.NewClaimer("run")
	// A test process does not look like a live mill holder: say the other claimer is alive.
	st, err := store.Open(ctx, e.o.Paths.DB, store.Options{
		Now:        func() time.Time { return time.Unix(0, 0) },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return c.Owner == other.Owner, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.o.Store = st
	if err := e.o.Store.ClaimTasks(ctx, other, []string{p}); err != nil {
		t.Fatal(err)
	}

	res, out := e.smSync(t)
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskPublished {
		t.Errorf("parent = %s, want still published\n%s", pt.Status, out)
	}
	busy := false
	for _, b := range res.Busy {
		busy = busy || b.TaskID == p
	}
	if !busy {
		t.Errorf("busy = %+v, want %s", res.Busy, p)
	}
	waits := false
	for _, n := range res.NeedsRepublish {
		waits = waits || (n.TaskID == c && n.After == p)
	}
	if !waits {
		t.Errorf("needs republish = %+v, want %s after %s\n%s", res.NeedsRepublish, c, p, out)
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c); got != before {
		t.Errorf("review/%s moved from %s to %s: published into the merged parent", c, before, got)
	}
	if docs := e.mpHookDocs(t, c); len(docs) != 0 {
		t.Errorf("the hook ran %d times for %s: %v", len(docs), c, docs)
	}
	if ct, _ := e.o.Store.GetTask(ctx, c); ct.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published", ct.Status, ct.Reason)
	}
}

func TestForgeMergedParentMissingFromBaseFailsNamingSync(t *testing.T) {
	t.Parallel()
	e := fpRepublishSetup(t)
	ctx := context.Background()
	p, c := e.ids["p"], e.ids["c"]
	fpForge(t, e.smEnv, false)
	before := git(t, e.bare, "rev-parse", "refs/heads/review/"+c)

	e.out.Reset()
	_, err := Sync(ctx, e.o)
	if err == nil {
		t.Fatalf("sync succeeded, want an error\n%s", e.out.String())
	}
	for _, want := range []string{c + " was not published", "review/" + p, "merged", "`mill sync`"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
	if got := git(t, e.bare, "rev-parse", "refs/heads/review/"+c); got != before {
		t.Errorf("review/%s moved from %s to %s", c, before, got)
	}
	if docs := e.mpHookDocs(t, c); len(docs) != 0 {
		t.Errorf("the hook ran %d times for %s: %v", len(docs), c, docs)
	}
	if pt, _ := e.o.Store.GetTask(ctx, p); pt.Status != store.TaskPublished {
		t.Errorf("parent = %s, want published", pt.Status)
	}
	if ct, _ := e.o.Store.GetTask(ctx, c); ct.Status != store.TaskPublished {
		t.Errorf("child = %s (%q), want published", ct.Status, ct.Reason)
	}
}
