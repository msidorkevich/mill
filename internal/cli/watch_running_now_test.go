package cli

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// wrnGates gives task id of root a running gate command, held by this live process, and a
// queued gate command behind it. It returns the id of the running one.
func wrnGates(t *testing.T, root, id string) int64 {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	at := time.Now()
	running, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: id, Key: "gate " + id + " first"}, at)
	if err != nil || !queued {
		t.Fatalf("queue the first gate of %s: %d, %v, %v", id, running, queued, err)
	}
	c, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), at)
	if err != nil || !ok || c.ID != running {
		t.Fatalf("claim the first gate of %s = %+v, %v, %v; want command %d", id, c, ok, err, running)
	}
	if _, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: id}, at); err != nil || !queued {
		t.Fatalf("queue the second gate of %s: %v, %v", id, queued, err)
	}
	return running
}

// wrnLine returns the line of out that starts with prefix, or "".
func wrnLine(out, prefix string) string {
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			return l
		}
	}
	return ""
}

func TestWatchShowsQueuedGateReason(t *testing.T) {
	t.Parallel()
	root := watchRepo(t)
	running := wrnGates(t, root, "g1/b")

	r := run(t, root, nil, "watch", "--once", "--interval", groupBWatchInterval)
	if r.code != ExitOK {
		t.Fatalf("watch: %+v", r)
	}
	if l := wrnLine(r.stdout, "gate g1/b  running "); l == "" || strings.Contains(l, "waits:") {
		t.Errorf("watch lacks the running gate row of g1/b without a wait:\n%s", r.stdout)
	}
	waits := fmt.Sprintf("  waits: its task runs another command (gate %d)", running)
	if l := wrnLine(r.stdout, "gate g1/b  queued "); !strings.HasSuffix(l, waits) {
		t.Errorf("queued gate row of g1/b = %q, want it to end in %q:\n%s", l, waits, r.stdout)
	}
	// The agent of g1/a has its row, and the table after the rows and a blank line.
	if wrnLine(r.stdout, "g1/a  implement #2  running ") == "" {
		t.Errorf("watch lacks the agent row of g1/a:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, waits+"\n") || !strings.Contains(r.stdout, "\n\nTASK  ATTEMPT  ROLE") ||
		!strings.Contains(r.stdout, "1,234") || !strings.Contains(r.stdout, "~$0.50") {
		t.Errorf("watch lacks the token and cost table after the rows:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "nothing running") {
		t.Errorf("watch says nothing running:\n%s", r.stdout)
	}

	// A task selection keeps the rows of its task only.
	r = run(t, root, nil, "watch", "g1/a", "--once", "--interval", groupBWatchInterval)
	if r.code != ExitOK || strings.Contains(r.stdout, "gate g1/b") || wrnLine(r.stdout, "g1/a  implement #2") == "" {
		t.Errorf("watch g1/a: %+v", r)
	}
	r = run(t, root, nil, "watch", "g1/b", "--once", "--interval", groupBWatchInterval)
	if r.code != ExitOK || wrnLine(r.stdout, "gate g1/b  queued ") == "" || strings.Contains(r.stdout, "g1/a") {
		t.Errorf("watch g1/b: %+v", r)
	}
}
