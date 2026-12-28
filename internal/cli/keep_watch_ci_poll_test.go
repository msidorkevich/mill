package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestKeepWatchCIPollMarksGreenPRReadyWhileCombinedCheckIsBlocked(t *testing.T) {
	for _, args := range [][]string{{"keep", "g2", "--watch"}, {"keep", "--watch"}} {
		t.Run(strings.Join(args[1:], " "), func(t *testing.T) {
			root, h := ciPollPublished(t, "1m")
			h.ciPollScript(t, "g2/a", "pending", "")
			h.ciPollScript(t, "g2/b", "pending", "")
			h.ciPollCalls(t)

			// The watch's first pass of g2 is in its combined check, blocked on a barrier. (A
			// stand-in: the real combined check claims the ready tasks, and a claimed task is
			// busy to the CI poll.)
			barrier, inCheck := make(chan struct{}), make(chan struct{})
			var once sync.Once
			orig := keeperPassFn
			keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
				if o.Goal == "g2" {
					first := false
					once.Do(func() { first = true })
					if first {
						close(inCheck)
						select {
						case <-barrier:
						case <-ctx.Done():
						}
					}
				}
				return orig(ctx, o)
			}
			t.Cleanup(func() { keeperPassFn = orig })
			released := false
			defer func() {
				if !released {
					close(barrier)
				}
			}()

			var mu sync.Mutex
			now := time.Now()
			clock := func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
			waits, next := make(chan time.Duration), make(chan bool)
			env := Env{Stdout: &syncBuffer{}, Stderr: &syncBuffer{}, Dir: root, Now: clock,
				// The passes wait until the watch ends.
				KeepWait: func(ctx context.Context, d time.Duration) bool {
					<-ctx.Done()
					return false
				},
				// Each wait of the CI poll is sent once its round ended; the clock moves by it.
				MergeWait: func(ctx context.Context, d time.Duration) bool {
					select {
					case waits <- d:
					case <-ctx.Done():
						return false
					}
					select {
					case ok := <-next:
						mu.Lock()
						now = now.Add(d)
						mu.Unlock()
						return ok
					case <-ctx.Done():
						return false
					}
				}}
			ctx, cancel := context.WithCancel(testenv.HangContext(t))
			defer cancel()
			code, end := swuGo("keep --watch returned", func() int { return Run(ctx, env, args) })

			// The poll waits the 1m default (no --interval) before its first round: the pass
			// polls CI at its start, and this one is blocked before it does.
			if d := testenv.ReceiveUntil(t, "the CI poll's first wait", waits, end); d != time.Minute {
				t.Errorf("first CI poll wait = %s, want the default interval 1m0s", d)
			}
			testenv.ReceiveUntil(t, "the combined check to block on its barrier", inCheck, end)
			s := openTestStore(t, root)
			h.ciPollCalls(t)
			start := clock()

			// One interval of the injected clock later, the first round finds CI pending.
			testenv.SendUntil(t, "the first CI poll round's start", next, true, end)
			if d := testenv.ReceiveUntil(t, "the first CI poll round to end", waits, end); d != time.Minute {
				t.Errorf("second CI poll wait = %s, want 1m0s", d)
			}
			if got := clock().Sub(start); got != time.Minute {
				t.Errorf("the first round ran %s after the watch started, want one interval 1m0s", got)
			}
			if calls := h.ciPollCalls(t); !slices.Contains(calls, "g2/a") {
				t.Errorf("first round queried %v, want g2/a", calls)
			}
			if n := ciPollEventCount(t, s, "g2/a"); n != 1 {
				t.Errorf("g2/a has %d CI events after the first round, want pending recorded", n)
			}
			if n := runCIPollMarkedReady(t, s, "g2/a"); n != 0 {
				t.Fatalf("g2/a marked ready %d times while CI was pending", n)
			}

			// CI turns green while the combined check is still blocked: the next round, one more
			// interval later, records it and marks the PR ready.
			h.ciPollScript(t, "g2/a", "success", "")
			testenv.SendUntil(t, "the second CI poll round's start", next, true, end)
			if d := testenv.ReceiveUntil(t, "the second CI poll round to end", waits, end); d != time.Minute {
				t.Errorf("third CI poll wait = %s, want 1m0s", d)
			}
			if got := clock().Sub(start); got != 2*time.Minute {
				t.Errorf("the second round ran %s after the watch started, want two intervals 2m0s", got)
			}
			if calls := h.ciPollCalls(t); !slices.Contains(calls, "g2/a") {
				t.Errorf("second round queried %v, want g2/a", calls)
			}
			if n := ciPollEventCount(t, s, "g2/a"); n != 2 {
				t.Errorf("g2/a has %d CI events, want pending and success recorded", n)
			}
			if st, _ := statusOf(t, s, "g2/a"); st != store.TaskCIGreen {
				t.Errorf("g2/a = %s after CI turned green, want %s", st, store.TaskCIGreen)
			}
			if n := runCIPollMarkedReady(t, s, "g2/a"); n != 1 {
				t.Fatalf("g2/a marked ready %d times while the combined check is blocked, want 1\nstdout: %s\nstderr: %s",
					n, env.Stdout, env.Stderr)
			}

			released = true
			close(barrier)
			cancel()
			if c := testenv.Receive(t, "the watch to end", code); c != ExitOK {
				t.Errorf("keep --watch = %d, want %d\nstderr: %s", c, ExitOK, env.Stderr)
			}
		})
	}
}

func TestKeepWatchCIPollDefaultIntervalIsOneMinute(t *testing.T) {
	t.Parallel()
	var out, errb bytes.Buffer
	code := Run(context.Background(), Env{Stdout: &out, Stderr: &errb, Dir: t.TempDir()}, []string{"keep", "--help"})
	if code != ExitOK {
		t.Fatalf("keep --help = %d\n%s", code, errb.String())
	}
	help := out.String() + errb.String()
	if !strings.Contains(help, "1m0s") || strings.Contains(help, "5m0s") {
		t.Errorf("keep --help lacks the 1m0s default of --interval:\n%s", help)
	}
}

func TestKeepWatchCIPollKeepsJSONStdoutJSONOnly(t *testing.T) {
	t.Parallel()
	root, h := ciPollPublished(t, "1m")
	h.ciPollScript(t, "g2/a", "pending", "")
	h.ciPollScript(t, "g2/b", "pending", "")

	passEnded, next, roundDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var passOnce, pollCalls sync.Mutex
	passes, polls := 0, 0
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	env := Env{Stdout: stdout, Stderr: stderr, Dir: root,
		// The first pass reports its end; then the passes wait until the watch ends.
		KeepWait: func(ctx context.Context, d time.Duration) bool {
			passOnce.Lock()
			passes++
			first := passes == 1
			passOnce.Unlock()
			if first {
				close(passEnded)
			}
			<-ctx.Done()
			return false
		},
		// The CI poll runs one round when released, then reports it and waits until the end.
		MergeWait: func(ctx context.Context, d time.Duration) bool {
			pollCalls.Lock()
			polls++
			n := polls
			pollCalls.Unlock()
			if n == 1 {
				select {
				case <-next:
					return true
				case <-ctx.Done():
					return false
				}
			}
			if n == 2 {
				close(roundDone)
			}
			<-ctx.Done()
			return false
		}}
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	code, end := swuGo("keep --watch returned", func() int { return Run(ctx, env, []string{"keep", "g2", "--watch", "--json"}) })

	testenv.ReceiveUntil(t, "the first pass to end", passEnded, end)
	// CI turns green; the poll's round records it, printing its lines, and marks the PR ready.
	h.ciPollScript(t, "g2/a", "success", "")
	close(next)
	testenv.ReceiveUntil(t, "the CI poll round to end", roundDone, end)
	s := openTestStore(t, root)
	if n := runCIPollMarkedReady(t, s, "g2/a"); n != 1 {
		t.Fatalf("g2/a marked ready %d times by the CI poll, want 1\nstderr: %s", n, stderr)
	}
	cancel()
	if c := testenv.Receive(t, "the watch to end", code); c != ExitOK {
		t.Errorf("keep --watch --json = %d, want %d\nstderr: %s", c, ExitOK, stderr)
	}

	if !strings.Contains(stderr.String(), "g2/a: CI success") {
		t.Errorf("stderr lacks the CI poll's line for g2/a:\n%s", stderr)
	}
	out := stdout.String()
	if strings.Contains(out, "CI success") || strings.Contains(out, "CI pending") {
		t.Errorf("stdout holds CI poll lines with --json:\n%s", out)
	}
	dec := json.NewDecoder(strings.NewReader(out))
	for {
		var v any
		err := dec.Decode(&v)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("stdout of keep --watch --json is not only JSON documents: %v\n%s", err, out)
		}
	}
}
