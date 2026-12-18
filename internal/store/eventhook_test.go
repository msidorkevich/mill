package store

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

const hookRoot = "/work/alpha"

// liveSet is an injected ClaimAlive: a claim is alive while its owner is in the set.
type liveSet struct {
	mu   sync.Mutex
	live map[string]bool
}

func (l *liveSet) set(owner string, alive bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.live[owner] = alive
}

func (l *liveSet) alive(c TaskClaim) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.live[c.Owner], nil
}

// hookStores opens n Store handles on one database scoped to root, sharing live.
func hookStores(t *testing.T, root string, n int, live *liveSet) []*Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mill.db")
	var out []*Store
	for range n {
		s, err := Open(context.Background(), path, Options{
			Now:        func() time.Time { return fixed },
			Repo:       Repo{Root: root},
			ClaimAlive: live.alive,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		out = append(out, s)
	}
	return out
}

func hookClaimer(t *testing.T, live *liveSet) Claimer {
	t.Helper()
	c := NewClaimerFor("run", []string{"mill", "run"})
	live.set(c.Owner, true)
	return c
}

func appendStatus(t *testing.T, s *Store, goalID string) int64 {
	t.Helper()
	seq, err := s.AppendEvent(context.Background(), "task-status", goalID, "", TaskStatusData{Status: "running"})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

func seqs(evs []Event) []int64 {
	var out []int64
	for _, e := range evs {
		out = append(out, e.Seq)
	}
	return out
}

func TestEventHookFirstClaimStartsAtNewestEventWithoutReplay(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	s := hookStores(t, hookRoot, 1, live)[0]
	g, err := s.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	appendStatus(t, s, g.ID)
	newest := appendStatus(t, s, g.ID)
	h := hookClaimer(t, live)

	c, ok, err := s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil || !ok || !c.Initialized || c.To != newest || len(c.Events) != 0 {
		t.Fatalf("first claim = %+v, %v, %v; want initialized at seq %d with no events", c, ok, err, newest)
	}
	c, ok, err = s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil || !ok || c.Initialized || c.From != newest || c.To != newest || len(c.Events) != 0 {
		t.Fatalf("second claim = %+v, %v, %v; want an empty range at seq %d (no replay)", c, ok, err, newest)
	}
}

func TestEventHookClaimReturnsNewTaskStatusEventsAndAdvanceMovesPast(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	path := filepath.Join(t.TempDir(), "mill.db")
	openRepo := func(root string) *Store {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }, Repo: Repo{Root: root}, ClaimAlive: live.alive})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	s, other := openRepo(hookRoot), openRepo("/work/beta")
	g, err := s.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	og, err := other.CreateGoal(ctx, "other", nil)
	if err != nil {
		t.Fatal(err)
	}
	h := hookClaimer(t, live)
	if _, _, err := s.ClaimEventHookRange(ctx, hookRoot, h); err != nil {
		t.Fatal(err)
	}

	first := appendStatus(t, s, g.ID)
	appendStatus(t, other, og.ID) // another repository's event
	if _, err := s.AppendEvent(ctx, "goal-status", g.ID, "", map[string]string{"status": "running"}); err != nil {
		t.Fatal(err)
	}
	second := appendStatus(t, s, g.ID)
	tail, err := s.AppendEvent(ctx, "goal-status", g.ID, "", map[string]string{"status": "done"})
	if err != nil {
		t.Fatal(err)
	}

	c, ok, err := s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil || !ok || c.Initialized {
		t.Fatalf("claim = %+v, %v, %v; want a claim", c, ok, err)
	}
	if got := seqs(c.Events); !slices.Equal(got, []int64{first, second}) || c.To != tail {
		t.Fatalf("claim events %v up to %d; want task-status events [%d %d] up to %d", got, c.To, first, second, tail)
	}
	if err := s.AdvanceEventHookCursor(ctx, hookRoot, h, c.To); err != nil {
		t.Fatal(err)
	}
	c, ok, err = s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil || !ok || c.From != tail || len(c.Events) != 0 {
		t.Fatalf("claim after advance = %+v, %v, %v; want an empty range after %d", c, ok, err, tail)
	}
}

func TestEventHookConcurrentClaimsDeliverEveryEventOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	stores := hookStores(t, hookRoot, 3, live)
	writer := stores[2]
	g, err := writer.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	if c, _, err := stores[0].ClaimEventHookRange(ctx, hookRoot, hookClaimer(t, live)); err != nil || !c.Initialized {
		t.Fatalf("initialize = %+v, %v", c, err)
	}

	const n = 60
	var mu sync.Mutex
	var appended, delivered []int64
	type span struct{ from, to int64 }
	var spans []span
	done := make(chan struct{})
	stop := sync.OnceFunc(func() { close(done) })
	defer stop()

	var wg sync.WaitGroup
	errs := make(chan error, 3)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for range n {
			seq, err := writer.AppendEvent(ctx, "task-status", g.ID, "", TaskStatusData{Status: "running"})
			if err != nil {
				errs <- err
				return
			}
			mu.Lock()
			appended = append(appended, seq)
			mu.Unlock()
		}
	}()
	for _, s := range stores[:2] {
		h := hookClaimer(t, live)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					return
				default:
				}
				c, ok, err := s.ClaimEventHookRange(ctx, hookRoot, h)
				if err != nil {
					errs <- err
					return
				}
				if !ok || c.From == c.To {
					if ok {
						if err := s.AdvanceEventHookCursor(ctx, hookRoot, h, c.To); err != nil {
							errs <- err
							return
						}
					}
					continue
				}
				mu.Lock()
				spans = append(spans, span{c.From, c.To})
				delivered = append(delivered, seqs(c.Events)...)
				mu.Unlock()
				if err := s.AdvanceEventHookCursor(ctx, hookRoot, h, c.To); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	// Wait until every event is delivered or a goroutine failed.
	testenv.Eventually(t, fmt.Sprintf("delivery of %d events", n), func() bool {
		mu.Lock()
		got := len(delivered)
		mu.Unlock()
		return got >= n || len(errs) > 0
	})
	stop()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}

	slices.Sort(delivered)
	slices.Sort(appended)
	if !slices.Equal(delivered, appended) {
		t.Fatalf("delivered %v; want each appended event once: %v", delivered, appended)
	}
	slices.SortFunc(spans, func(a, b span) int { return int(a.from - b.from) })
	for i := 1; i < len(spans); i++ {
		if spans[i].from < spans[i-1].to {
			t.Fatalf("claimed ranges overlap: (%d, %d] and (%d, %d]", spans[i-1].from, spans[i-1].to, spans[i].from, spans[i].to)
		}
	}
}

func TestEventHookTakesOverDeadHolderAndSkipsLiveHolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	stores := hookStores(t, hookRoot, 2, live)
	a, b := stores[0], stores[1]
	g, err := a.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	ha, hb := hookClaimer(t, live), hookClaimer(t, live)
	if _, _, err := a.ClaimEventHookRange(ctx, hookRoot, ha); err != nil {
		t.Fatal(err)
	}
	seq := appendStatus(t, a, g.ID)
	if c, ok, err := a.ClaimEventHookRange(ctx, hookRoot, ha); err != nil || !ok || len(c.Events) != 1 {
		t.Fatalf("claim by a = %+v, %v, %v; want the event", c, ok, err)
	}

	if c, ok, err := b.ClaimEventHookRange(ctx, hookRoot, hb); err != nil || ok {
		t.Fatalf("claim by b while a is alive = %+v, %v, %v; want skipped", c, ok, err)
	}

	live.set(ha.Owner, false)
	c, ok, err := b.ClaimEventHookRange(ctx, hookRoot, hb)
	if err != nil || !ok || !slices.Equal(seqs(c.Events), []int64{seq}) {
		t.Fatalf("claim by b after a died = %+v, %v, %v; want the event %d taken over", c, ok, err, seq)
	}
	if err := b.AdvanceEventHookCursor(ctx, hookRoot, hb, c.To); err != nil {
		t.Fatal(err)
	}
}

func TestEventHookAdvanceByLostHolderFailsAndKeepsCursor(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	s := hookStores(t, hookRoot, 1, live)[0]
	g, err := s.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	ha, hb := hookClaimer(t, live), hookClaimer(t, live)
	init, _, err := s.ClaimEventHookRange(ctx, hookRoot, ha)
	if err != nil {
		t.Fatal(err)
	}
	appendStatus(t, s, g.ID)
	ca, _, err := s.ClaimEventHookRange(ctx, hookRoot, ha)
	if err != nil {
		t.Fatal(err)
	}
	live.set(ha.Owner, false)
	cb, ok, err := s.ClaimEventHookRange(ctx, hookRoot, hb)
	if err != nil || !ok {
		t.Fatalf("take over = %+v, %v, %v", cb, ok, err)
	}

	err = s.AdvanceEventHookCursor(ctx, hookRoot, ha, ca.To)
	if err == nil || !strings.Contains(err.Error(), "claim") || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("advance by the old holder = %v; want an error saying the claim was lost", err)
	}
	if err := s.SetReportedNeeds(ctx, hookRoot, ha, []string{"x"}); err == nil || !strings.Contains(err.Error(), "lost") {
		t.Fatalf("set reported needs by the old holder = %v; want an error saying the claim was lost", err)
	}
	// b still holds the claim from the unmoved cursor.
	again, ok, err := s.ClaimEventHookRange(ctx, hookRoot, hb)
	if err != nil || !ok || again.From != init.To || len(again.Events) != 1 {
		t.Fatalf("claim after the failed advance = %+v, %v, %v; want the cursor still at %d", again, ok, err, init.To)
	}
}

func TestEventHookReportedNeedsRoundTripAndResetClearsState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := &liveSet{live: map[string]bool{}}
	s := hookStores(t, hookRoot, 1, live)[0]
	g, err := s.CreateGoal(ctx, "g", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ResetEventHook(ctx, hookRoot); err != nil {
		t.Fatalf("reset with no state: %v", err)
	}
	if keys, init, err := s.ReportedNeeds(ctx, hookRoot); err != nil || init || keys != nil {
		t.Fatalf("ReportedNeeds before any = %v, %v, %v; want none", keys, init, err)
	}
	h := hookClaimer(t, live)
	if _, _, err := s.ClaimEventHookRange(ctx, hookRoot, h); err != nil {
		t.Fatal(err)
	}
	appendStatus(t, s, g.ID)
	c, _, err := s.ClaimEventHookRange(ctx, hookRoot, h)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"g1/a:blocked", "g1:review"}
	if err := s.SetReportedNeeds(ctx, hookRoot, h, want); err != nil {
		t.Fatal(err)
	}
	if keys, init, err := s.ReportedNeeds(ctx, hookRoot); err != nil || !init || !slices.Equal(keys, want) {
		t.Fatalf("ReportedNeeds = %v, %v, %v; want %v", keys, init, err, want)
	}
	if err := s.SetReportedNeeds(ctx, hookRoot, h, nil); err != nil {
		t.Fatal(err)
	}
	if keys, init, err := s.ReportedNeeds(ctx, hookRoot); err != nil || !init || len(keys) != 0 {
		t.Fatalf("ReportedNeeds after setting none = %v, %v, %v; want initialized and empty", keys, init, err)
	}
	if err := s.SetReportedNeeds(ctx, hookRoot, h, want); err != nil {
		t.Fatal(err)
	}

	// The claim is still held (not advanced): reset clears it with the cursor and keys.
	if err := s.ResetEventHook(ctx, hookRoot); err != nil {
		t.Fatal(err)
	}
	if keys, init, err := s.ReportedNeeds(ctx, hookRoot); err != nil || init || keys != nil {
		t.Fatalf("ReportedNeeds after reset = %v, %v, %v; want none", keys, init, err)
	}
	if err := s.AdvanceEventHookCursor(ctx, hookRoot, h, c.To); err == nil {
		t.Fatal("advance after reset succeeded; want the claim lost")
	}
	other := hookClaimer(t, live)
	newest := appendStatus(t, s, g.ID)
	if c, ok, err := s.ClaimEventHookRange(ctx, hookRoot, other); err != nil || !ok || !c.Initialized || c.To != newest {
		t.Fatalf("claim after reset = %+v, %v, %v; want the cursor started again at %d", c, ok, err, newest)
	}
	if err := s.ResetEventHook(ctx, hookRoot); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetEventHook(ctx, hookRoot); err != nil {
		t.Fatalf("second reset: %v", err)
	}
}
