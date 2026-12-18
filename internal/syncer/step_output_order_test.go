package syncer

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// stepOutWriter is a buffer safe for concurrent writes, so that steps writing straight to
// the parent Out show up as misordered lines and not as a corrupted buffer.
type stepOutWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *stepOutWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *stepOutWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// stepOutStack is pipelinedRestackStack cut down to two steps: p moved, and its published
// descendants t1 <- t2 are due to be restacked and re-published. t3 is left out of the sync.
func stepOutStack(t *testing.T) (Options, *pipelinedRestackHost, map[string]string) {
	t.Helper()
	o, h, wts := pipelinedRestackStack(t, 2)
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, "g1/t3", store.TaskPending)
	for _, id := range []string{"g1/p", "g1/t1", "g1/t2"} {
		if _, err := o.Store.AppendEvent(ctx, "task-verdict", "g1", id, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
			t.Fatal(err)
		}
	}
	pub := func(id string) {
		t.Helper()
		if _, err := publish.Publish(ctx, publish.Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, TaskID: id}); err != nil {
			t.Fatalf("publish %s: %v", id, err)
		}
	}
	setHead := func(sha string) {
		t.Helper()
		git(t, wts["g1/p"], "reset", "-q", "--hard", sha)
		br, err := o.Store.GetBranch(ctx, "g1/p")
		if err != nil {
			t.Fatal(err)
		}
		br.HeadSHA, br.GateSHA = sha, sha
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	// Publish the stack at the head t1 was based on, then p again at its new head.
	pb, err := o.Store.GetBranch(ctx, "g1/p")
	if err != nil {
		t.Fatal(err)
	}
	t1, err := o.Store.GetBranch(ctx, "g1/t1")
	if err != nil {
		t.Fatal(err)
	}
	setHead(t1.BaseSHA)
	pub("g1/p")
	pub("g1/t1")
	pub("g1/t2")
	setHead(pb.HeadSHA)
	pub("g1/p")
	return o, h, wts
}

func TestStepOutputOfPipelinedSyncIsGroupedInStackOrder(t *testing.T) {
	t.Parallel()
	o, h, wts := stepOutStack(t)
	o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	// t1's gate holds until t2's gate starts, which is after t2's restack line is written: so
	// t2 writes between t1's restack line and t1's publish lines.
	t2Gating := make(chan struct{})
	var once sync.Once
	h.hold[wts["g1/t2"]] = func(context.Context) { once.Do(func() { close(t2Gating) }) }
	h.hold[wts["g1/t1"]] = func(ctx context.Context) {
		pipelinedRestackUntil(t, ctx, "the start of t2's gate while t1's gate was running", func() bool {
			select {
			case <-t2Gating:
				return true
			default:
				return false
			}
		})
	}
	out := &stepOutWriter{}
	o.Out = out
	res, err := Sync(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Restacked) != 2 || len(res.Republished) != 2 || len(res.Blocked) != 0 {
		t.Fatalf("restacked %+v, republished %+v, blocked %+v\n%s", res.Restacked, res.Republished, res.Blocked, out)
	}

	// One group per step, in stack order; each line is identified by how it starts.
	var want []string
	for _, id := range []string{"g1/t1", "g1/t2"} {
		want = append(want,
			id+": restacked onto ",
			id+": republished ",
			"hook on_update for "+id+": https://example.test/pr/1")
	}
	got := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(got) != len(want) {
		t.Fatalf("output has %d lines, want %d:\n%s", len(got), len(want), out)
	}
	for i, prefix := range want {
		if !strings.HasPrefix(got[i], prefix) {
			t.Errorf("line %d = %q, want it to start with %q; output:\n%s", i+1, got[i], prefix, out)
		}
	}
}
