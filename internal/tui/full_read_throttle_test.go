package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// frtStore counts the full reads (ListGoals calls) and records the goals each per-goal read
// was asked for.
type frtStore struct {
	*store.Store
	mu    sync.Mutex
	lists int
	// reads holds, by read name, the goal ids of every call.
	reads map[string][]string
}

func (s *frtStore) frtRecord(name string, ids ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.reads == nil {
		s.reads = map[string][]string{}
	}
	s.reads[name] = append(s.reads[name], ids...)
}

// frtCount returns how often goal was read by the read name.
func (s *frtStore) frtCount(name, goal string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, id := range s.reads[name] {
		if id == goal {
			n++
		}
	}
	return n
}

func (s *frtStore) frtLists() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lists
}

func (s *frtStore) ListGoals(ctx context.Context) ([]store.Goal, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.Store.ListGoals(ctx)
}

func (s *frtStore) GoalTasks(ctx context.Context, id string) ([]store.Task, error) {
	s.frtRecord("tasks", id)
	return s.Store.GoalTasks(ctx, id)
}

func (s *frtStore) GoalTaskDeps(ctx context.Context, ids []string) (map[string][]string, error) {
	s.frtRecord("deps", ids...)
	return s.Store.GoalTaskDeps(ctx, ids)
}

func (s *frtStore) GoalAttemptStats(ctx context.Context, ids []string) (map[string]store.TaskAttemptStat, error) {
	s.frtRecord("stats", ids...)
	return s.Store.GoalAttemptStats(ctx, ids)
}

func (s *frtStore) UsagesOfGoals(ctx context.Context, ids []string) (map[string]budget.Usage, error) {
	s.frtRecord("usages", ids...)
	return s.Store.UsagesOfGoals(ctx, ids)
}

// frtFixture is a dashboard over a counting store with an injected clock.
type frtFixture struct {
	st    *store.Store
	s     *frtStore
	m     *Model
	now   time.Time
	ids   []string
	write int
}

// frtSetup seeds two approved goals in st (a new store at the fixed clock when nil) and builds
// a sized dashboard with FullReadMin min. It does not tick.
func frtSetup(t *testing.T, min time.Duration, st *store.Store) *frtFixture {
	t.Helper()
	if st == nil {
		st = bulkReadOpen(t)
	}
	fx := &frtFixture{st: st, s: &frtStore{Store: st}, now: clock}
	fx.ids = bulkReadSeed(t, st, 2, 2)
	fx.m = New(Options{
		Store:        fx.s,
		Paths:        project.PathsAt(t.TempDir()),
		Runner:       NewFakeRunner(),
		Now:          func() time.Time { return fx.now },
		Getenv:       func(string) string { return "" },
		LookPath:     func(string) (string, error) { return "", errors.New("not found") },
		PollInterval: time.Millisecond,
		FullReadMin:  min,
		NeedsRefresh: time.Hour,
		ShowClosed:   true, // the finished goal these tests read is a landed one
	})
	fx.m.Update(tea.WindowSizeMsg{Width: 200, Height: 40})
	return fx
}

// frtTick advances the injected clock by d, delivers a tick and settles its read. It reports
// whether the tick did a full read.
func (fx *frtFixture) frtTick(d time.Duration) bool {
	before := fx.s.frtLists()
	fx.now = fx.now.Add(d)
	asyncTick(fx.m, fx.now)
	return fx.s.frtLists() > before
}

// frtWrite changes the reason of the first goal's t1, which moves the change token, and
// returns the new reason.
func (fx *frtFixture) frtWrite(t *testing.T) string {
	t.Helper()
	fx.write++
	reason := fmt.Sprintf("frt write %d", fx.write)
	if err := fx.st.SetTaskStatus(context.Background(), fx.ids[0]+"/t1", store.TaskBlocked, "", reason); err != nil {
		t.Fatal(err)
	}
	return reason
}

// frtReason returns the reason the snapshot shows for the first goal's t1.
func (fx *frtFixture) frtReason() string {
	for _, gt := range fx.m.snap.Tasks[fx.ids[0]] {
		if gt.ID == fx.ids[0]+"/t1" {
			return gt.Reason
		}
	}
	return ""
}

func TestFullReadsAtMostOncePerFullReadMinWhileTheTokenMoves(t *testing.T) {
	t.Parallel()
	const min = 30 * time.Millisecond
	fx := frtSetup(t, min, nil)
	if !fx.frtTick(0) {
		t.Fatal("the first tick did no full read")
	}
	var at []time.Duration // injected time of each later full read
	for range 20 {
		fx.frtWrite(t)
		if fx.frtTick(5 * time.Millisecond) {
			at = append(at, fx.now.Sub(clock))
		}
	}
	want := []time.Duration{30 * time.Millisecond, 60 * time.Millisecond, 90 * time.Millisecond}
	if fmt.Sprint(at) != fmt.Sprint(want) {
		t.Errorf("full reads at %v over 100ms of a token moving every 5ms, want %v", at, want)
	}
}

func TestFullReadPicksUpAStoppedTokenAtTheFirstTickAfterFullReadMin(t *testing.T) {
	t.Parallel()
	const min = 30 * time.Millisecond
	fx := frtSetup(t, min, nil)
	fx.frtTick(0)
	reason := fx.frtWrite(t)
	for i := range 5 { // 5ms .. 25ms: held back
		if fx.frtTick(5 * time.Millisecond) {
			t.Fatalf("tick %d, %v after the full read, read the store in full", i+1, fx.now.Sub(clock))
		}
	}
	if got := fx.frtReason(); got == reason {
		t.Fatal("the write shows before FullReadMin passed")
	}
	if !fx.frtTick(5 * time.Millisecond) { // 30ms
		t.Fatal("the first tick after FullReadMin did no full read")
	}
	if got := fx.frtReason(); got != reason {
		t.Errorf("reason after the read = %q, want %q", got, reason)
	}
	if fx.frtTick(5 * time.Millisecond) {
		t.Error("a tick after the token stopped read the store in full again")
	}
}

func TestFullReadForcedAndFirstReadsAreNeverThrottled(t *testing.T) {
	t.Parallel()
	fx := frtSetup(t, time.Hour, nil)
	if !fx.frtTick(0) {
		t.Fatal("the first tick did no full read")
	}
	reason := fx.frtWrite(t)
	if fx.frtTick(time.Millisecond) {
		t.Fatal("an unforced tick within FullReadMin read the store in full")
	}
	before := fx.s.frtLists()
	asyncSettle(fx.m, fx.m.poll())
	if got := fx.s.frtLists(); got != before+1 {
		t.Fatalf("full reads after a forced poll = %d, want %d", got, before+1)
	}
	if got := fx.frtReason(); got != reason {
		t.Errorf("reason after the forced read = %q, want %q", got, reason)
	}
	// A forced read with an unmoved token is not held back either.
	asyncSettle(fx.m, fx.m.poll())
	if got := fx.s.frtLists(); got != before+2 {
		t.Errorf("full reads after a second forced poll = %d, want %d", got, before+2)
	}
}

// frtRead delivers a tick at the fixture's clock plus d and returns the snapshotMsg its read
// produced, without applying it.
func (fx *frtFixture) frtRead(t *testing.T, d time.Duration) tea.Msg {
	t.Helper()
	fx.now = fx.now.Add(d)
	_, cmd := fx.m.Update(tickMsg(fx.now))
	rest, ticked := splitTick(t, cmd)
	if !ticked || len(rest) != 1 {
		t.Fatalf("tick returned %d commands besides the next tick (ticked %v), want the read", len(rest), ticked)
	}
	return rest[0]()
}

func TestUnchangedRedrawReturnsNoRenderCommandAndTheSameFrame(t *testing.T) {
	t.Parallel()
	fx := frtSetup(t, 0, nil)
	fx.frtTick(0)
	press(fx.m, "down", "tab") // the first goal's tasks, nothing running
	frame := fx.m.View()
	for i := range 3 {
		msg := fx.frtRead(t, 5*time.Millisecond)
		if got := fx.m.View(); got != frame {
			t.Fatalf("tick %d: the frame changed when the read started:\n%s", i, got)
		}
		_, cmd := fx.m.Update(msg)
		if cmd != nil {
			t.Fatalf("tick %d: an unchanged snapshot returned a command", i)
		}
		if got := fx.m.View(); got != frame {
			t.Fatalf("tick %d: an unchanged snapshot changed the frame:\n%s\nwant:\n%s", i, got, frame)
		}
	}
	// A tick while a read is in flight that changes no elapsed time returns only the next tick.
	read := fx.m.poll()
	fx.now = fx.now.Add(5 * time.Millisecond)
	_, cmd := fx.m.Update(tickMsg(fx.now))
	if rest, ticked := splitTick(t, cmd); len(rest) != 0 || !ticked {
		t.Errorf("a tick during a read returned %d commands besides the next tick, want none", len(rest))
	}
	if got := fx.m.View(); got != frame {
		t.Errorf("a tick during a read changed the frame:\n%s", got)
	}
	asyncSettle(fx.m, read)
}

func TestUnchangedRedrawStillMovesAShownElapsedTime(t *testing.T) {
	t.Parallel()
	fx := frtSetup(t, 0, nil)
	ctx := context.Background()
	task := fx.ids[0] + "/t0"
	if err := fx.st.SetTaskStatus(ctx, task, store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.st.StartAttempt(ctx, task, 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	fx.frtTick(0)
	press(fx.m, "down", "tab")
	frame := fx.m.View()
	// Less than the shown second: nothing to draw.
	fx.m.Update(fx.frtRead(t, 5*time.Millisecond))
	if got := fx.m.View(); got != frame {
		t.Fatalf("a tick within the shown second changed the frame:\n%s", got)
	}
	fx.m.Update(fx.frtRead(t, time.Second))
	got := screen(fx.m)
	if !strings.Contains(got, "0m01s") {
		t.Errorf("the elapsed time did not advance to 0m01s:\n%s", got)
	}
}
