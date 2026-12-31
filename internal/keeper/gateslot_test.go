package keeper

import (
	"bytes"
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

const gateSlotPipelinePoll = time.Millisecond

// gateSlotPipelineWriter is a progress writer safe to read while Combined writes to it.
type gateSlotPipelineWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *gateSlotPipelineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *gateSlotPipelineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// gateSlotPipelineHold takes the only gate slot as another holder would; it fails the test
// when a slot was left held. Release it with the returned func.
func gateSlotPipelineHold(t *testing.T, s *store.Store) func() {
	t.Helper()
	release, err := s.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, gateSlotPipelinePoll, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGateSlotCombinedCheckReleasesSlotAfterRedProbes(t *testing.T) {
	t.Parallel()
	// No pipeline: the slot comes from the store with max_parallel_gates from the config.
	e := combinedSetup(t, "test ! -f b.txt", []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil || res.Passed || res.Culprit == "" || len(res.Probes) < 2 {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	gateSlotPipelineHold(t, e.o.Store)()
}
