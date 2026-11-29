package syncer

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// A background gate's progress (here t1's red gate, which finishes only after t2 is
// restacked) is handed back with its own step, before the progress of later steps.
func TestPipelinedRestackBackgroundProgressAppearsInStackOrder(t *testing.T) {
	t.Parallel()
	o, h, wts := pipelinedRestackStack(t, 2)
	h.fail[wts["g1/t1"]] = true
	h.hold[wts["g1/t1"]] = func(ctx context.Context) { pipelinedRestackWaitEvent(ctx, o.Store, "g1/t2", "task-restacked") }
	out := &bytes.Buffer{}
	o.Out = out
	if _, err := Sync(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	blocked, restacked := strings.Index(text, "g1/t1: blocked:"), strings.Index(text, "g1/t2: restacked")
	if blocked < 0 || restacked < 0 || blocked > restacked {
		t.Errorf("t1's gate failure is not reported before t2's restack:\n%s", text)
	}
}
