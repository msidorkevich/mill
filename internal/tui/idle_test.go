package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// idleStore counts the calls the dashboard makes on the store: tokens are ChangeToken calls,
// lists are ListGoals calls (one per full read) and queries are all other read calls.
type idleStore struct {
	*store.Store
	tokens, lists, queries int
}

func (s *idleStore) ChangeToken(ctx context.Context) (int64, error) {
	s.tokens++
	return s.Store.ChangeToken(ctx)
}

func (s *idleStore) ListGoals(ctx context.Context) ([]store.Goal, error) {
	s.lists++
	s.queries++
	return s.Store.ListGoals(ctx)
}

func (s *idleStore) AllTaskDeps(ctx context.Context) (map[string][]string, error) {
	s.queries++
	return s.Store.AllTaskDeps(ctx)
}

func (s *idleStore) TaskAttemptStats(ctx context.Context) (map[string]store.TaskAttemptStat, error) {
	s.queries++
	return s.Store.TaskAttemptStats(ctx)
}

func (s *idleStore) GoalUsages(ctx context.Context) (map[string]budget.Usage, error) {
	s.queries++
	return s.Store.GoalUsages(ctx)
}

func (s *idleStore) GoalTaskStamps(ctx context.Context) (map[string]store.GoalTaskStamp, error) {
	s.queries++
	return s.Store.GoalTaskStamps(ctx)
}

func (s *idleStore) GoalTasks(ctx context.Context, id string) ([]store.Task, error) {
	s.queries++
	return s.Store.GoalTasks(ctx, id)
}

func (s *idleStore) ReviewTasks(ctx context.Context) ([]store.ReviewTask, error) {
	s.queries++
	return s.Store.ReviewTasks(ctx)
}

func (s *idleStore) RunningAttempts(ctx context.Context) ([]store.Attempt, error) {
	s.queries++
	return s.Store.RunningAttempts(ctx)
}

func (s *idleStore) RunningStages(ctx context.Context) ([]store.RunningStage, error) {
	s.queries++
	return s.Store.RunningStages(ctx)
}

func (s *idleStore) Attempts(ctx context.Context, id string) ([]store.Attempt, error) {
	s.queries++
	return s.Store.Attempts(ctx, id)
}

func (s *idleStore) GetBranch(ctx context.Context, id string) (store.Branch, error) {
	s.queries++
	return s.Store.GetBranch(ctx, id)
}

// idleFixture is a dashboard over a counting store, with a fake clock and a counting Needs.
type idleFixture struct {
	s     *idleStore
	m     *Model
	now   time.Time
	needs int
}

func idleSetup(t *testing.T, s *store.Store, needsRefresh time.Duration) *idleFixture {
	t.Helper()
	fx := &idleFixture{s: &idleStore{Store: s}, now: clock}
	fx.m = New(Options{
		Store:    fx.s,
		Paths:    project.PathsAt(t.TempDir()),
		Runner:   NewFakeRunner(),
		Now:      func() time.Time { return fx.now },
		Getenv:   func(string) string { return "" },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Needs: func(context.Context) ([]needs.Item, error) {
			fx.needs++
			return nil, nil
		},
		NeedsRefresh: needsRefresh,
	})
	fx.m.Update(tea.WindowSizeMsg{Width: 200, Height: 50})
	return fx
}

// idleTick advances the fake clock by d and delivers a tick.
func (fx *idleFixture) idleTick(d time.Duration) {
	fx.now = fx.now.Add(d)
	asyncTick(fx.m, fx.now)
}

func TestIdleTicksReadOnlyTheChangeToken(t *testing.T) {
	t.Parallel()
	fx := idleSetup(t, seed(t), time.Hour) // no fallback Needs refresh within the test
	fx.idleTick(0)
	queries := fx.s.queries
	if fx.s.lists != 1 || fx.needs != 1 || queries == 0 {
		t.Fatalf("first tick: %d full reads, %d Needs, %d queries; want 1, 1, >0", fx.s.lists, fx.needs, queries)
	}
	for range 100 {
		fx.idleTick(time.Second)
	}
	if fx.s.lists != 1 || fx.s.queries != queries {
		t.Errorf("after 100 idle ticks: %d full reads, %d queries; want 1, %d", fx.s.lists, fx.s.queries, queries)
	}
	if fx.needs != 1 {
		t.Errorf("after 100 idle ticks: Needs computed %d times, want 1", fx.needs)
	}
	if fx.s.tokens != 101 {
		t.Errorf("token reads = %d, want 101", fx.s.tokens)
	}
}

func TestIdleWriteTriggersOneFullRead(t *testing.T) {
	t.Parallel()
	s := seed(t)
	fx := idleSetup(t, s, time.Hour)
	fx.idleTick(0)
	press(fx.m, "down", "tab", "down") // g1, Tasks pane, task b
	for range 10 {
		fx.idleTick(time.Second)
	}
	if strings.Contains(screen(fx.m), "failed") {
		t.Fatalf("g1/b shows failed before the write:\n%s", screen(fx.m))
	}
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskFailed, "", "check failed"); err != nil {
		t.Fatal(err)
	}
	fx.idleTick(time.Second)
	if fx.s.lists != 2 {
		t.Errorf("full reads after the write = %d, want 2", fx.s.lists)
	}
	if !strings.Contains(screen(fx.m), "failed") {
		t.Errorf("the status change does not show:\n%s", screen(fx.m))
	}
	for range 10 {
		fx.idleTick(time.Second)
	}
	if fx.s.lists != 2 || fx.needs != 2 {
		t.Errorf("after more idle ticks: %d full reads, %d Needs; want 2, 2", fx.s.lists, fx.needs)
	}
}

func TestIdleElapsedAdvancesWithoutFullReads(t *testing.T) {
	t.Parallel()
	s := seed(t)
	ctx := context.Background()
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "g1/b", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	fx := idleSetup(t, s, time.Hour)
	fx.idleTick(0)
	press(fx.m, "down", "tab")
	fx.idleTick(65 * time.Second)
	if got := screen(fx.m); !strings.Contains(got, "1m05s") {
		t.Fatalf("no elapsed 1m05s:\n%s", got)
	}
	fx.idleTick(60 * time.Second)
	if got := screen(fx.m); !strings.Contains(got, "2m05s") {
		t.Errorf("elapsed did not advance to 2m05s:\n%s", got)
	}
	if fx.s.lists != 1 {
		t.Errorf("full reads = %d, want 1", fx.s.lists)
	}
}

func TestIdleNeedsRefreshesAtFallbackInterval(t *testing.T) {
	t.Parallel()
	fx := idleSetup(t, seed(t), 0) // 0 = the default, 30s
	fx.idleTick(0)
	for range 29 {
		fx.idleTick(time.Second)
	}
	if fx.needs != 1 {
		t.Fatalf("Needs computed %d times within 29s, want 1", fx.needs)
	}
	fx.idleTick(time.Second)
	if fx.needs != 2 {
		t.Errorf("Needs computed %d times at 30s, want 2", fx.needs)
	}
	for range 30 {
		fx.idleTick(time.Second)
	}
	if fx.needs != 3 {
		t.Errorf("Needs computed %d times at 60s, want 3", fx.needs)
	}
	if fx.s.lists != 1 {
		t.Errorf("full reads = %d, want 1: the fallback refreshes Needs only", fx.s.lists)
	}
}
