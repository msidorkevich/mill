//go:build e2e

package cli

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// bmrE2EImplementers is the number of implementer attempts recorded for task id.
func bmrE2EImplementers(t *testing.T, s *store.Store, id string) (n int) {
	t.Helper()
	as, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Role == "implementer" {
			n++
		}
	}
	return n
}

// bmrE2EStillUp fails the test when the run has ended or reached its summary.
func bmrE2EStillUp(t *testing.T, r *asyncRun, when string) {
	t.Helper()
	select {
	case code := <-r.done:
		r.done <- code
		t.Fatalf("the run ended (exit %d) %s:\n%s%s", code, when, r.stdout, r.stderr)
	default:
	}
	if out := r.stdout.String(); strings.Contains(out, "Done:") || strings.Contains(out, "Nothing to run") {
		t.Fatalf("the run reached its summary %s:\n%s", when, out)
	}
}

// TestBmrE2ERunRepublishesBaseMovedBlockAfterParentLands is not parallel: it replaces the
// process-wide tree builder (publish.SetTreeBuilder), which every publish reads.
func TestBmrE2ERunRepublishesBaseMovedBlockAfterParentLands(t *testing.T) {
	g := newGates(t)
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt"})
	root, bare := ramRepo(t, g, script, "max_parallel = 2\nmax_parallel_gates = 2\nmax_in_flight = 2\n")
	s := openTestStore(t, root)

	// The base moves under c: while moved is set, every tree built for c's gated head has a
	// path its parent does not own, which is what a moved base looks like to the own-paths rule.
	// Other publishes and dry runs of the tree are not touched.
	var moved atomic.Bool
	var refusals atomic.Int32
	var cHead atomic.Value
	inner := extraPathBuilder("moved.txt")
	t.Cleanup(publish.SetTreeBuilder(func(ctx context.Context, dir, start, head, parent string) (string, []string, error) {
		if h, _ := cHead.Load().(string); h != "" && head == h && moved.Load() {
			refusals.Add(1)
			return inner(ctx, dir, start, head, parent)
		}
		return gitx.ApplyTree(ctx, dir, start, head, parent)
	}))

	// Merge checks run every millisecond and are not parked: only the run can republish c.
	r := rmrStart(t, root, g, func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) })

	waitHeld(t, s, r, "g1/c")
	waitStatus(t, s, r, "g1/p", store.TaskPublished)
	head, _ := rmrHead(t, s, "g1/c")
	cHead.Store(head)
	moved.Store(true)
	g.release(t, "g1-c")

	// c's publish is refused: it is blocked, keeps its approval and says how to retry.
	var blocked store.Task
	testenv.Eventually(t, "g1/c to be blocked by the refused publish", func() bool {
		tk, err := s.GetTask(context.Background(), "g1/c")
		if err != nil {
			t.Fatal(err)
		}
		blocked = tk
		return tk.Status == store.TaskBlocked && tk.PublishBlocked != 0
	})
	if refusals.Load() == 0 {
		t.Fatal("the moved base was never seen by a publish of g1/c")
	}
	if !strings.Contains(blocked.Reason, "mill run g1 --retry-blocked") || !strings.Contains(blocked.Reason, "moved.txt") {
		t.Errorf("block reason does not name the extra path and `mill run g1 --retry-blocked`: %q", blocked.Reason)
	}
	if blocked.PublishBlockCause != store.PublishBlockBaseMoved {
		t.Errorf("PublishBlockCause = %q, want %q", blocked.PublishBlockCause, store.PublishBlockBaseMoved)
	}
	if !blocked.Approved {
		t.Error("g1/c lost its approval when its publish was refused")
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/g1/c"]; ok {
		t.Error("g1/c was pushed although its publish was refused")
	}
	implementers := bmrE2EImplementers(t, s, "g1/c")
	if implementers != 1 {
		t.Fatalf("g1/c has %d implementer attempts when blocked, want 1", implementers)
	}
	bmrE2EStillUp(t, r, "while g1/c was blocked")

	// p lands on the forge: the same run moves, gates and publishes c, with no operator command.
	moved.Store(false)
	mergeReview(t, forge(t, bare), "g1/p")
	waitStatus(t, s, r, "g1/p", store.TaskLanded)
	waitStatus(t, s, r, "g1/c", store.TaskPublished)

	c, err := s.GetTask(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if c.PublishBlockCause != "" || c.PublishBlocked != 0 {
		t.Errorf("g1/c still carries the publish block (cause %q, mark %d)", c.PublishBlockCause, c.PublishBlocked)
	}
	if n := bmrE2EImplementers(t, s, "g1/c"); n != implementers {
		t.Errorf("g1/c has %d implementer attempts after the republish, want %d (no new attempt)", n, implementers)
	}
	b, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if b.Base != "main" {
		t.Errorf("g1/c base = %q, want main", b.Base)
	}
	if ref := remoteRefs(t, bare)["refs/heads/review/g1/c"]; ref == "" || ref != b.PublishedSHA {
		t.Errorf("remote review/g1/c = %q, want the published commit %q", ref, b.PublishedSHA)
	}
	bmrE2EStillUp(t, r, "after g1/c published")
}
