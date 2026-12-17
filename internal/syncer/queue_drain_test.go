package syncer

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

func TestSyncDrainMoveRunsOnlyForATaskThatConflictsWithTheBase(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		conflict bool
		moved    []string
		status   string
	}{
		{"conflict", true, []string{"g1/a"}, store.TaskBlocked},
		{"no conflict", false, nil, store.TaskPublished},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			o, _, out := queueGoal(t, true)
			ctx := context.Background()
			if _, err := o.Store.AppendEvent(ctx, "task-verdict", "g1", "g1/a", map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
				t.Fatal(err)
			}
			if err := o.Store.ApproveTask(ctx, "g1/a", 0); err != nil {
				t.Fatal(err)
			}
			if tc.conflict {
				if err := os.WriteFile(filepath.Join(o.Paths.Root, "a.txt"), []byte("someone else's a\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				git(t, o.Paths.Root, "add", "a.txt")
				git(t, o.Paths.Root, "commit", "-q", "-m", "main: a.txt")
				git(t, o.Paths.Root, "push", "-q", "origin", "HEAD:main")
			}
			var moved []string
			o.DrainMove = func(_ context.Context, tk store.Task) error {
				moved = append(moved, tk.ID)
				return errors.New("the move gave up")
			}
			if _, err := Sync(ctx, o); err != nil {
				t.Fatal(err)
			}
			tk, err := o.Store.GetTask(ctx, "g1/a")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(moved, tc.moved) || tk.Status != tc.status || strings.Contains(tk.Reason, "the move gave up") != tc.conflict {
				t.Errorf("moved %v, g1/a = %s (%s); want %v and %s\n%s", moved, tk.Status, tk.Reason, tc.moved, tc.status, out)
			}
		})
	}
}

// queueGoal is stackedGoal with a green gate, manual publishing and the child g1/b approved,
// so it sits in the approval queue behind its unpublished parent g1/a.
func queueGoal(t *testing.T, drain bool) (Options, string, *bytes.Buffer) {
	t.Helper()
	o := stackedGoal(t, false)
	o.Cfg.CheckCmd = "true"
	o.Cfg.Publish = "manual"
	o.Cfg.CleanOnLand = "off"
	o.SkipCIStatus = true
	o.DrainQueue = drain
	var out bytes.Buffer
	o.Out = &out
	ctx := context.Background()
	if _, err := o.Store.AppendEvent(ctx, "task-verdict", "g1", "g1/b", map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
		t.Fatal(err)
	}
	if err := o.Store.ApproveTask(ctx, "g1/b", 0); err != nil {
		t.Fatal(err)
	}
	return o, git(t, o.Paths.Root, "remote", "get-url", "origin"), &out
}

func TestSyncDrainQueuePublishesQueuedChildAfterLandingAndRestackingParent(t *testing.T) {
	t.Parallel()
	o, bare, out := queueGoal(t, true)
	ctx := context.Background()
	landStackedParent(t, o, bare)
	tip := git(t, o.Paths.Root, "rev-parse", "mill/g1/a")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 1 || res.Landed[0].TaskID != "g1/a" {
		t.Fatalf("landed = %+v", res.Landed)
	}
	if len(res.Restacked) != 1 || res.Restacked[0].TaskID != "g1/b" || res.Restacked[0].OntoSHA != tip {
		t.Fatalf("restacked = %+v", res.Restacked)
	}
	if len(res.Queue.Published) != 1 || res.Queue.Published[0].TaskID != "g1/b" || len(res.Queue.Waiting) != 0 {
		t.Fatalf("queue = %+v (blocked %+v)\n%s", res.Queue, res.Blocked, out)
	}
	br, err := o.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	// Published after the restack: from the child's new head, on the landed parent.
	if br.Base != "main" || br.BaseSHA != tip || br.HeadSHA != res.Restacked[0].NewHead {
		t.Errorf("child branch = %+v, want restacked onto main at %s", br, tip)
	}
	pub := git(t, bare, "rev-parse", "refs/heads/"+res.Queue.Published[0].Ref)
	if pub != res.Queue.Published[0].SHA || pub != br.PublishedSHA {
		t.Errorf("remote %s = %s, queue sha %s, recorded %s", res.Queue.Published[0].Ref, pub, res.Queue.Published[0].SHA, br.PublishedSHA)
	}
	if got := git(t, bare, "rev-list", "--parents", "-n1", pub); got != pub+" "+tip {
		t.Errorf("published parents = %q, want %s", got, tip)
	}
	if tk, _ := o.Store.GetTask(ctx, "g1/b"); tk.Status != store.TaskPublished {
		t.Errorf("g1/b status = %s, want published", tk.Status)
	}
	log := out.String()
	l, r, p := strings.Index(log, "g1/a: landed"), strings.Index(log, "g1/b: restacked"), strings.Index(log, "g1/b: published from the queue")
	if l < 0 || r < 0 || p < 0 || l > p || r > p {
		t.Errorf("drain did not run after landing and restacking:\n%s", log)
	}
}

func TestSyncWithoutDrainQueuePublishesNothingFromTheQueue(t *testing.T) {
	t.Parallel()
	o, bare, out := queueGoal(t, false)
	ctx := context.Background()
	landStackedParent(t, o, bare)

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 1 || len(res.Restacked) != 1 {
		t.Fatalf("landed = %+v, restacked = %+v", res.Landed, res.Restacked)
	}
	if res.Queue.Published == nil || res.Queue.Waiting == nil || len(res.Queue.Published) != 0 || len(res.Queue.Waiting) != 0 {
		t.Errorf("queue = %#v, want empty lists", res.Queue)
	}
	if refs := git(t, bare, "for-each-ref", "refs/heads/review"); refs != "" {
		t.Errorf("remote review branches = %q\n%s", refs, out)
	}
	tk, err := o.Store.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified || !tk.Approved {
		t.Errorf("g1/b = %s approved=%v, want verified and still queued", tk.Status, tk.Approved)
	}
}

func TestSyncDrainQueueReportsChildWaitingForUnpublishedParent(t *testing.T) {
	t.Parallel()
	o, bare, out := queueGoal(t, true)
	ctx := context.Background()

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Queue.Published) != 0 || len(res.Queue.Waiting) != 1 || res.Queue.Waiting[0].TaskID != "g1/b" ||
		!strings.Contains(res.Queue.Waiting[0].Reason, "g1/a") {
		t.Fatalf("queue = %+v\n%s", res.Queue, out)
	}
	if refs := git(t, bare, "for-each-ref", "refs/heads/review"); refs != "" {
		t.Errorf("remote review branches = %q", refs)
	}
	if tk, _ := o.Store.GetTask(ctx, "g1/b"); tk.Status != store.TaskVerified || !tk.Approved {
		t.Errorf("g1/b = %s approved=%v, want verified and still queued", tk.Status, tk.Approved)
	}
}
