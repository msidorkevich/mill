package approvalq

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// publishedWithEqualTree publishes task a's branch as a commit with the same tree as its head
// but another id, and records it as a's published commit. It returns that commit.
func publishedWithEqualTree(t *testing.T, e *env) string {
	t.Helper()
	ctx := context.Background()
	a := e.id("a")
	br, err := e.s.GetBranch(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	tree := git(t, e.root, "rev-parse", br.HeadSHA+"^{tree}")
	pub := git(t, e.root, "commit-tree", tree, "-p", br.HeadSHA, "-m", "published copy")
	git(t, e.root, "push", "-q", "origin", pub+":refs/heads/review/"+a)
	if err := e.s.SetBranchPublished(ctx, a, "review/"+a, pub); err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestDrainRepublishesVerifiedTaskWithEqualTree(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	hookLog := e.marker + ".hooks"
	e.cfg.OnPublish = "echo publish >> " + hookLog
	e.cfg.OnUpdate = "echo update >> " + hookLog
	a, b := e.id("a"), e.id("b")
	pub := publishedWithEqualTree(t, e)

	res := e.drain(t)

	got, err := e.s.GetBranch(context.Background(), a)
	if err != nil {
		t.Fatal(err)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskPublished || got.PublishedSHA != pub {
		t.Errorf("a = %s at %q, want published at %s\nlog:\n%s", tk.Status, got.PublishedSHA, pub, e.out)
	}
	want := a + ": already published at " + pub[:8] + " with no new changes; published again"
	if !strings.Contains(e.out.String(), want) {
		t.Errorf("log lacks %q:\n%s", want, e.out)
	}
	if len(res.Published) != 1 || res.Published[0].TaskID != b {
		t.Errorf("published = %+v, want only %s\nlog:\n%s", res.Published, b, e.out)
	}
	if tk := e.task(t, "b"); tk.Status != store.TaskPublished {
		t.Errorf("b = %s, want published (stacked on a)\nlog:\n%s", tk.Status, e.out)
	}
	// Only b ran a hook: a was not published again.
	raw, err := os.ReadFile(hookLog)
	if err != nil {
		t.Fatalf("no hook ran for b: %v", err)
	}
	if n := strings.Count(string(raw), "\n"); n != 1 {
		t.Errorf("%d hooks ran (%q), want 1 (b's)", n, raw)
	}
}
