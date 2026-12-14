package tui

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/store"
)

// gatedStore counts ListGoals calls and, while gate is set, holds each until released.
type gatedStore struct {
	Store
	calls atomic.Int32
	gate  chan struct{} // set before the read starts; closed to release it
	// entered receives once per ListGoals call while gate is set.
	entered chan struct{}
	fail    atomic.Bool
}

func (s *gatedStore) ListGoals(ctx context.Context) ([]store.Goal, error) {
	s.calls.Add(1)
	if s.gate != nil {
		s.entered <- struct{}{}
		<-s.gate
	}
	if s.fail.Load() {
		return nil, errors.New("store is locked")
	}
	return s.Store.ListGoals(ctx)
}

// runAsync runs cmd in a goroutine and returns its message, failing after a deadline.
func runAsync(t *testing.T, cmd tea.Cmd) tea.Msg {
	t.Helper()
	got := make(chan tea.Msg, 1)
	go func() { got <- cmd() }()
	select {
	case msg := <-got:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("no message within 5s")
		return nil
	}
}

// splitTick returns the commands of a tick's batch other than the next tick, and whether the
// next tick was among them.
func splitTick(t *testing.T, cmd tea.Cmd) ([]tea.Cmd, bool) {
	t.Helper()
	if cmd == nil {
		return nil, false
	}
	if reflect.ValueOf(cmd).Pointer() == tickCode {
		return nil, true // a batch of one command is that command
	}
	msg := cmd()
	b, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Cmd{func() tea.Msg { return msg }}, false
	}
	var rest []tea.Cmd
	ticked := false
	for _, c := range b {
		switch {
		case c == nil:
		case reflect.ValueOf(c).Pointer() == tickCode:
			ticked = true
		default:
			rest = append(rest, c)
		}
	}
	return rest, ticked
}

func TestTickReadsTheStoreOnlyInsideTheReturnedCommand(t *testing.T) {
	t.Parallel()
	s := &gatedStore{Store: seed(t)}
	m := New(dashOptions(t, s))
	_, cmd := m.Update(tickMsg(clock))
	if n := s.calls.Load(); n != 0 {
		t.Fatalf("Update read the store %d times on the Update goroutine", n)
	}
	asyncSettle(m, cmd)
	if n := s.calls.Load(); n != 1 {
		t.Fatalf("ListGoals calls after settling = %d, want 1", n)
	}
	if len(m.snap.Goals) == 0 {
		t.Fatal("the settled read applied no goals")
	}
}

func TestReadInFlightTicksOnlyAdvanceTimeAndForcedPollRunsOnceAfter(t *testing.T) {
	t.Parallel()
	s := &gatedStore{Store: seed(t)}
	now := clock
	opts := dashOptions(t, s)
	opts.Now = func() time.Time { return now }
	m := New(opts)
	asyncTick(m, clock) // the first read, ungated
	m.focus = paneTasks
	sel, _ := m.goals.selected()

	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 4)
	read := m.poll()
	if read == nil {
		t.Fatal("a forced poll after a settled read started no read")
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- read() }()
	select {
	case <-s.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not reach the store within 5s")
	}

	// Keys are handled while the read is in flight.
	press(m, "shift+tab")
	press(m, "tab")
	now = clock.Add(time.Minute)
	_, cmd := m.Update(tickMsg(now))
	rest, ticked := splitTick(t, cmd)
	if !ticked {
		t.Error("a tick during a read did not schedule the next tick")
	}
	for _, c := range rest {
		runAsync(t, c) // a read here would block on the gate and fail the deadline
	}
	if !m.snap.At.Equal(now) {
		t.Errorf("snapshot time = %v during a read, want %v", m.snap.At, now)
	}
	if m.poll() != nil || m.poll() != nil {
		t.Error("a forced poll during a read started a read")
	}
	if n := s.calls.Load(); n != 2 {
		t.Fatalf("ListGoals calls during the read = %d, want 2", n)
	}

	close(s.gate)
	var msg tea.Msg
	select {
	case msg = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not finish within 5s")
	}
	_, cmd = m.Update(msg)
	asyncSettle(m, cmd)
	if n := s.calls.Load(); n != 3 {
		t.Errorf("ListGoals calls after the in-flight read = %d, want 3 (exactly one forced read)", n)
	}
	if g, _ := m.goals.selected(); g.ID != sel.ID || m.focus != paneTasks || m.overlay != overlayNone {
		t.Errorf("applying snapshots changed the selection: goal %s focus %v overlay %v", g.ID, m.focus, m.overlay)
	}

	s.fail.Store(true)
	goals := len(m.snap.Goals)
	asyncSettle(m, m.poll())
	if m.snap.Err == nil || len(m.snap.Goals) != goals {
		t.Errorf("a failed read: err %v, %d goals, want the error and the previous %d goals", m.snap.Err, len(m.snap.Goals), goals)
	}
}

// asyncReadWait waits for a signal on ch, failing the test after a deadline.
func asyncReadWait(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen within 5s", what)
	}
}

// asyncReadMsg waits for the message of a read started in a goroutine.
func asyncReadMsg(t *testing.T, done <-chan tea.Msg) tea.Msg {
	t.Helper()
	select {
	case msg := <-done:
		return msg
	case <-time.After(5 * time.Second):
		t.Fatal("the read did not finish within 5s")
		return nil
	}
}

func TestAsyncKeyHandledWhileReadBlocked(t *testing.T) {
	t.Parallel()
	base := seed(t)
	s := &gatedStore{Store: base}
	opts := dashOptions(t, s)
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(m, clock) // the first settled read
	before, _ := m.goals.selected()
	if before.Title != "Polish the docs" {
		t.Fatalf("selected goal = %q, want the newest goal", before.Title)
	}

	// A write moves the change token, so the next tick reads in full.
	if _, err := base.CreateGoal(context.Background(), "Ship the release", nil); err != nil {
		t.Fatal(err)
	}
	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 4)
	callsBefore := s.calls.Load()
	_, cmd := m.Update(tickMsg(clock.Add(time.Second)))
	rest, _ := splitTick(t, cmd)
	if len(rest) != 1 {
		t.Fatalf("a tick returned %d read commands, want 1", len(rest))
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- rest[0]() }()
	asyncReadWait(t, s.entered, "the read reaching ListGoals")

	// The key is handled at once, with the read still blocked.
	press(m, "down")
	after, _ := m.goals.selected()
	cursor := m.goals.cursor
	if after.ID == before.ID || cursor != 1 {
		t.Fatalf("selection stayed on %s (cursor %d) after down during a blocked read", before.ID, cursor)
	}

	// Another tick starts no second read.
	_, cmd = m.Update(tickMsg(clock.Add(2 * time.Second)))
	more, _ := splitTick(t, cmd)
	for _, c := range more {
		runAsync(t, c) // a read here would block on the gate and miss the deadline
	}
	if n := s.calls.Load() - callsBefore; n != 1 {
		t.Fatalf("ListGoals calls while one read was in flight = %d, want 1", n)
	}

	close(s.gate)
	_, cmd = m.Update(asyncReadMsg(t, done))
	asyncSettle(m, cmd)
	if m.goals.cursor != cursor {
		t.Errorf("cursor after the read = %d, want %d kept", m.goals.cursor, cursor)
	}
	if !strings.Contains(screen(m), "Ship the release") {
		t.Errorf("the goal written during the read is not on screen:\n%s", screen(m))
	}
}

func TestAsyncForcedPollWhileReadingRunsAfter(t *testing.T) {
	t.Parallel()
	base := seed(t)
	s := &gatedStore{Store: base}
	m := New(dashOptions(t, s))
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(m, clock)

	if _, err := base.CreateGoal(context.Background(), "Ship the release", nil); err != nil {
		t.Fatal(err)
	}
	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 4)
	callsBefore := s.calls.Load()
	_, cmd := m.Update(tickMsg(clock.Add(time.Second)))
	rest, _ := splitTick(t, cmd)
	if len(rest) != 1 {
		t.Fatalf("a tick returned %d read commands, want 1", len(rest))
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- rest[0]() }()
	asyncReadWait(t, s.entered, "the read reaching ListGoals")

	if m.poll() != nil || m.poll() != nil {
		t.Fatal("a forced poll during a read started a read")
	}
	if n := s.calls.Load() - callsBefore; n != 1 {
		t.Fatalf("ListGoals calls during the blocked read = %d, want 1", n)
	}

	// The first read is applied; the forced poll's read follows, and only one.
	s.gate <- struct{}{} // release the first read alone; later reads pass ungated
	s.gate = nil
	_, cmd = m.Update(asyncReadMsg(t, done))
	asyncSettle(m, cmd)
	if n := s.calls.Load() - callsBefore; n != 2 {
		t.Errorf("ListGoals calls after the first read = %d, want 2 (one forced read after)", n)
	}
	if m.reading || m.pendingForce {
		t.Errorf("reading %v, pendingForce %v after settling, want both false", m.reading, m.pendingForce)
	}
}
