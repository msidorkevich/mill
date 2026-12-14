package tui

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// tornStore lists no goals on its first ListGoals call when hideFirst is set, and the store's
// goals afterwards. It counts the calls.
type tornStore struct {
	Store
	hideFirst bool
	calls     atomic.Int32
}

func (s *tornStore) ListGoals(ctx context.Context) ([]store.Goal, error) {
	if s.calls.Add(1) == 1 && s.hideFirst {
		return nil, nil
	}
	return s.Store.ListGoals(ctx)
}

// tornMsgs runs cmd and the batches it returns, without starting ticks, and returns the
// messages they produce.
func tornMsgs(cmd tea.Cmd) []tea.Msg {
	if cmd == nil || reflect.ValueOf(cmd).Pointer() == tickCode {
		return nil
	}
	msg := cmd()
	b, ok := msg.(tea.BatchMsg)
	if !ok {
		if msg == nil {
			return nil
		}
		return []tea.Msg{msg}
	}
	var out []tea.Msg
	for _, c := range b {
		out = append(out, tornMsgs(c)...)
	}
	return out
}

// tornRead returns the one snapshotMsg among the messages of cmd, failing when there is none
// or more than one; the other messages are fed to m.
func tornRead(t *testing.T, m *Model, cmd tea.Cmd) snapshotMsg {
	t.Helper()
	var reads []snapshotMsg
	for _, msg := range tornMsgs(cmd) {
		if r, ok := msg.(snapshotMsg); ok {
			reads = append(reads, r)
			continue
		}
		m.Update(msg)
	}
	if len(reads) != 1 {
		t.Fatalf("the command started %d reads, want 1", len(reads))
	}
	return reads[0]
}

// tornHasGoal reports whether s lists the goal id.
func tornHasGoal(s snapshot, id string) bool {
	for _, g := range s.Goals {
		if g.ID == id {
			return true
		}
	}
	return false
}

// tornNeedsFor returns the Needs items of s naming the goal id.
func tornNeedsFor(s snapshot, id string) []needs.Item {
	var out []needs.Item
	for _, it := range s.Needs {
		if it.GoalID == id {
			out = append(out, it)
		}
	}
	return out
}

func TestTornReadRereadsGoalsWhenNeedsNamesAGoalTheFirstReadLacked(t *testing.T) {
	t.Parallel()
	s := &tornStore{Store: seed(t), hideFirst: true}
	opts := dashOptions(t, s)
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		return []needs.Item{{Kind: needs.KindApprovePlan, GoalID: "g1", What: "approve the plan"}}, nil
	}
	m := New(opts)

	msg := tornRead(t, m, m.poll())
	if n := s.calls.Load(); n != 2 {
		t.Fatalf("ListGoals calls in the torn read = %d, want 2 (Goals read again after Needs)", n)
	}
	if !msg.torn {
		t.Error("the read that first saw an unknown goal is not marked torn")
	}
	_, cmd := m.Update(msg)
	if !tornHasGoal(m.snap, "g1") {
		t.Fatalf("applied goals %v lack g1", m.snap.Goals)
	}
	if got := tornNeedsFor(m.snap, "g1"); len(got) != 1 || got[0].Kind != needs.KindApprovePlan {
		t.Errorf("applied Needs for g1 = %+v, want the approve-plan item", got)
	}
	if !m.reading || m.pendingForce {
		t.Fatalf("after the torn apply: reading %v, pendingForce %v, want one read in flight", m.reading, m.pendingForce)
	}

	// The follow-up is a forced read: it reads the store though the token did not move.
	follow := tornRead(t, m, cmd)
	if n := s.calls.Load(); n != 3 {
		t.Errorf("ListGoals calls after the follow-up = %d, want 3", n)
	}
	if !follow.full || follow.torn {
		t.Errorf("follow-up read: full %v, torn %v, want a full, untorn read", follow.full, follow.torn)
	}
	_, cmd = m.Update(follow)
	for _, msg := range tornMsgs(cmd) {
		if _, ok := msg.(snapshotMsg); ok {
			t.Error("an untorn apply started another read")
		}
	}
	if m.reading || m.pendingForce {
		t.Errorf("reading %v, pendingForce %v after settling, want both false", m.reading, m.pendingForce)
	}
	if got := tornNeedsFor(m.snap, "g1"); len(got) != 1 {
		t.Errorf("Needs for g1 after the follow-up = %+v, want the approve-plan item", got)
	}
}

func TestTornReadDropsItemsNamingAGoalNeverListedAndReadsAgain(t *testing.T) {
	t.Parallel()
	s := &tornStore{Store: seed(t)}
	opts := dashOptions(t, s)
	opts.Needs = func(context.Context) ([]needs.Item, error) {
		return []needs.Item{
			{Kind: needs.KindApprovePlan, GoalID: "g9", What: "approve the plan"},
			{Kind: needs.KindApprovePlan, GoalID: "g1", What: "approve the plan"},
			{Kind: needs.KindNotesPR, What: "merge the notes PR"},
		}, nil
	}
	m := New(opts)

	msg := tornRead(t, m, m.poll())
	if n := s.calls.Load(); n != 2 {
		t.Fatalf("ListGoals calls in the torn read = %d, want 2", n)
	}
	_, cmd := m.Update(msg)
	if got := tornNeedsFor(m.snap, "g9"); len(got) != 0 {
		t.Errorf("applied Needs keep %+v naming a goal never listed", got)
	}
	if len(tornNeedsFor(m.snap, "g1")) != 1 || len(tornNeedsFor(m.snap, "")) != 1 {
		t.Errorf("applied Needs = %+v, want the g1 item and the goal-less item kept", m.snap.Needs)
	}
	if !m.reading || m.pendingForce {
		t.Fatalf("after the torn apply: reading %v, pendingForce %v, want one read in flight", m.reading, m.pendingForce)
	}
	// A forced poll while the follow-up is in flight starts no second read.
	if m.poll() != nil {
		t.Error("a forced poll during the follow-up read started a read")
	}

	follow := tornRead(t, m, cmd)
	if !follow.full || !follow.torn {
		t.Errorf("follow-up read: full %v, torn %v, want a full read that is torn again", follow.full, follow.torn)
	}
	if n := s.calls.Load(); n != 4 {
		t.Errorf("ListGoals calls after the follow-up = %d, want 4", n)
	}
	if got := tornNeedsFor(follow.snap, "g9"); len(got) != 0 {
		t.Errorf("follow-up snapshot keeps %+v naming a goal never listed", got)
	}
	_, cmd = m.Update(follow)
	if !m.reading || m.pendingForce {
		t.Errorf("after the torn follow-up's apply with a pending poll: reading %v, pendingForce %v, want exactly one read in flight", m.reading, m.pendingForce)
	}
	again := tornRead(t, m, cmd) // the pending poll's read; the torn follow-up asks for none
	_, cmd = m.Update(again)
	for _, msg := range tornMsgs(cmd) {
		if _, ok := msg.(snapshotMsg); ok {
			t.Error("a goal never listed keeps the dashboard reading")
		}
	}
	if m.reading || m.pendingForce {
		t.Errorf("reading %v, pendingForce %v after settling, want both false", m.reading, m.pendingForce)
	}
}
