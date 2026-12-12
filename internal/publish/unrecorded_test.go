package publish

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// keepGoingCommit is the commit a publish of o's task would push now, made by an earlier mill:
// its message differs in the cost. It also returns that message.
func keepGoingCommit(t *testing.T, o Options) (sha, msg string) {
	t.Helper()
	ctx := context.Background()
	root := o.Paths.Root
	tk, err := o.Store.GetTask(ctx, o.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	br, err := o.Store.GetBranch(ctx, o.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	st, err := stackOf(ctx, o.Store, o.Cfg, root, tk, br, "")
	if err != nil {
		t.Fatal(err)
	}
	tree, _, err := netChange(ctx, root, o.Cfg, o.TaskID, br, st)
	if err != nil {
		t.Fatal(err)
	}
	if msg, err = message(ctx, o.Store, o.Cfg, root, tk, br, st); err != nil {
		t.Fatal(err)
	}
	msg = strings.Replace(msg, "Cost: $", "Cost: $1", 1)
	return keepGoingCommitTree(t, o, tree, st.parentSHA, msg), msg
}

func keepGoingCommitTree(t *testing.T, o Options, tree, parent, msg string) string {
	t.Helper()
	sha, err := gitx.CommitTree(context.Background(), o.Paths.Root, tree, parent, msg)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

// keepGoingPushed puts review/t1 of the remote at sha without mill recording it.
func keepGoingPushed(t *testing.T, o Options, sha string) {
	t.Helper()
	git(t, o.Paths.Root, "push", "-q", "-f", "origin", sha+":refs/heads/review/t1")
}

func TestPublishAdoptsItsOwnUnrecordedPush(t *testing.T) {
	t.Parallel()
	// check publishes and wants one new event and hook run, and review/t1 at the published
	// commit, want when it is set.
	check := func(t *testing.T, o Options, bare, want string) {
		t.Helper()
		ctx := context.Background()
		var out bytes.Buffer
		o.Out = &out
		log := hookLog(t, &o)
		before := len(publishedOntos(t, o.Store, "t1"))
		res, err := Publish(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		if want != "" && res.SHA != want {
			t.Errorf("published %s, want the pushed %s", res.SHA, want)
		}
		if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != res.SHA {
			t.Errorf("remote review/t1 = %s, want %s", got, res.SHA)
		}
		br, err := o.Store.GetBranch(ctx, "t1")
		if err != nil {
			t.Fatal(err)
		}
		if br.PublishedSHA != res.SHA || br.PublishedRef != "review/t1" {
			t.Errorf("recorded %s at %s, want review/t1 at %s", br.PublishedRef, br.PublishedSHA, res.SHA)
		}
		if tk, _ := o.Store.GetTask(ctx, "t1"); tk.Status != store.TaskPublished {
			t.Errorf("status = %s", tk.Status)
		}
		if n := len(publishedOntos(t, o.Store, "t1")) - before; n != 1 {
			t.Errorf("%d task-published events, want 1", n)
		}
		if ok, err := keepGoingPublished(ctx, o.Store, "t1", res.SHA, ""); err != nil || !ok {
			t.Errorf("no task-published event names %s (%v)", res.SHA, err)
		}
		if n := len(hookDocs(t, log)); n != 1 {
			t.Errorf("the hook ran %d times, want 1", n)
		}
		if n := strings.Count(out.String(), "adopted mill's own unrecorded push"); n != 1 {
			t.Errorf("output names the adoption %d times, want 1:\n%s", n, &out)
		}
	}

	t.Run("first publish", func(t *testing.T) {
		t.Parallel()
		o, bare, _ := fixture(t)
		sha, _ := keepGoingCommit(t, o)
		keepGoingPushed(t, o, sha)
		check(t, o, bare, sha)
	})
	t.Run("re-publish", func(t *testing.T) {
		t.Parallel()
		o, bare, _ := dbPublished(t)
		sha, _ := keepGoingCommit(t, o)
		keepGoingPushed(t, o, sha)
		check(t, o, bare, sha)
	})
	// The remote is at a commit of mill's history that the branch row lost, and the task has
	// changed since: the new commit is pushed over it.
	for _, row := range []string{"an older commit", "no commit"} {
		t.Run("published commit, the row records "+row, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			o, bare, first := dbPublished(t)
			if _, err := Publish(ctx, o); err != nil {
				t.Fatal(err)
			}
			advance(t, o, store.Branch{TaskID: "t1"}, "third.txt")
			var err error
			if row == "no commit" {
				err = o.Store.UnpublishBranch(ctx, "t1")
			} else {
				err = o.Store.SetBranchPublished(ctx, "t1", "review/t1", first)
			}
			if err != nil {
				t.Fatal(err)
			}
			check(t, o, bare, "")
		})
	}
}

// Someone moved the remote branch back to a commit mill published before the recorded one.
func TestPublishRefusesARolledBackRemoteBranch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare, first := dbPublished(t)
	res, err := Publish(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	advance(t, o, store.Branch{TaskID: "t1"}, "third.txt")
	keepGoingPushed(t, o, first)
	if _, err := Publish(ctx, o); err == nil || !strings.Contains(err.Error(), "it must still be at "+strx.Short(res.SHA)) {
		t.Errorf("err = %v, want the push error", err)
	}
	if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != first {
		t.Errorf("remote review/t1 moved from %s to %s", first, got)
	}
	if br, _ := o.Store.GetBranch(ctx, "t1"); br.PublishedSHA != res.SHA {
		t.Errorf("recorded commit = %s, want %s", br.PublishedSHA, res.SHA)
	}
}

func TestPublishRefusesAnUnknownRemoteCommit(t *testing.T) {
	t.Parallel()
	for _, published := range []bool{false, true} {
		name := "first publish"
		if published {
			name = "re-publish"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var o Options
			var bare string
			if published {
				o, bare, _ = dbPublished(t)
			} else {
				o, bare, _ = fixture(t)
			}
			ctx := context.Background()
			repoID, err := o.Store.RepoID(ctx, o.Paths.Root)
			if err != nil {
				t.Fatal(err)
			}
			own, msg := keepGoingCommit(t, o)
			tree, parent := git(t, o.Paths.Root, "rev-parse", own+"^{tree}"), git(t, o.Paths.Root, "rev-parse", own+"^")
			parentTree := git(t, o.Paths.Root, "rev-parse", own+"^^{tree}")
			tk, _ := o.Store.GetTask(ctx, "t1")
			events := len(publishedOntos(t, o.Store, "t1"))
			for what, sha := range map[string]string{
				"no trailers":          keepGoingCommitTree(t, o, tree, parent, "someone's work\n"),
				"no Mill-Repo":         keepGoingCommitTree(t, o, tree, parent, strings.ReplaceAll(msg, "Mill-Repo: "+repoID+"\n", "")),
				"another task":         keepGoingCommitTree(t, o, tree, parent, strings.ReplaceAll(msg, "Mill-Task: t1", "Mill-Task: t11")),
				"two tasks":            keepGoingCommitTree(t, o, tree, parent, msg+"Mill-Task: t2\n"),
				"another repository":   keepGoingCommitTree(t, o, tree, parent, strings.ReplaceAll(msg, "Mill-Repo: "+repoID, "Mill-Repo: other")),
				"another tree":         keepGoingCommitTree(t, o, parentTree, parent, msg),
				"another parent":       keepGoingCommitTree(t, o, tree, own, msg),
				"no parent, same tree": keepGoingCommitTree(t, o, tree, "", msg),
			} {
				keepGoingPushed(t, o, sha)
				if _, err := Publish(ctx, o); err == nil || !strings.Contains(err.Error(), "if someone else moved the branch, fetch and inspect it before publishing again") ||
					!strings.Contains(err.Error(), "push review/t1 to") {
					t.Errorf("%s: err = %v, want the push error", what, err)
				}
				if got := git(t, bare, "rev-parse", "refs/heads/review/t1"); got != sha {
					t.Errorf("%s: remote review/t1 moved from %s to %s", what, sha, got)
				}
			}
			if now, _ := o.Store.GetTask(ctx, "t1"); now.Status != tk.Status || len(publishedOntos(t, o.Store, "t1")) != events {
				t.Errorf("a refused publish was recorded: status %s", now.Status)
			}
		})
	}
}
