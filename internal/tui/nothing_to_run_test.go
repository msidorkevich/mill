package tui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// nothingToRunStore is seed with g1/b blocked and g1/c waiting for it: nothing of g1 can start.
func nothingToRunStore(t *testing.T) *store.Store {
	t.Helper()
	s := seed(t)
	ctx := context.Background()
	if err := s.AddTaskDeps(ctx, "g1/c", []string{"g1/b"}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g1/b", store.TaskRunning)
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskBlocked, "", "budget used up\nsee the log"); err != nil {
		t.Fatal(err)
	}
	return s
}

// nothingToRunFocus opens the dashboard on s and selects what R acts on: g1 in the Goals pane,
// or an item of kind in Needs you.
func nothingToRunFocus(t *testing.T, s Store, kind string) (*Model, *FakeRunner) {
	t.Helper()
	if kind == "" {
		return newModel(t, s)
	}
	r := actModel(t, s)
	r.items.Store(&[]needs.Item{{Kind: kind, GoalID: "g1", TaskID: "g1/b", Title: "B", What: "run the goal", Command: "mill run g1", Key: "R"}})
	asyncSettle(r.m, r.m.poll())
	press(r.m, "tab", "tab")
	if _, it := r.m.needs.selected(); it.Kind != kind {
		t.Fatalf("selected item is %q, want %q", it.Kind, kind)
	}
	return r.m, r.f
}

// nothingToRunEach runs test once per place R is pressed in.
func nothingToRunEach(t *testing.T, test func(t *testing.T, kind string)) {
	for name, kind := range map[string]string{"goals pane": "", "run-goal item": needs.KindRunGoal, "stuck item": needs.KindStuck} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, kind)
		})
	}
}

func TestRunKeySaysNothingToRun(t *testing.T) {
	t.Parallel()
	nothingToRunEach(t, func(t *testing.T, kind string) {
		m, f := nothingToRunFocus(t, nothingToRunStore(t), kind)
		drain(m, press(m, "R"))
		if c := f.Calls(); len(c) != 0 {
			t.Errorf("R ran %+v, want nothing", c)
		}
		want := "nothing to run: g1/b is blocked (budget used up); press r on it to retry"
		if v := screen(m); !slices.Contains(strings.Split(v, "\n"), want) {
			t.Errorf("the screen lacks %q:\n%s", want, v)
		}
	})
}

func TestRunKeyStartsARunnableGoal(t *testing.T) {
	t.Parallel()
	nothingToRunEach(t, func(t *testing.T, kind string) {
		s := seed(t) // g1/c can start
		storetest.SetStatus(t, s, "g1/b", store.TaskBlocked)
		m, f := nothingToRunFocus(t, s, kind)
		drain(m, press(m, "R"))
		wantOneDetachedRun(t, f, m.opts.Paths.Root, "g1")
		if v := screen(m); strings.Contains(v, "nothing to run") {
			t.Errorf("the screen says there is nothing to run:\n%s", v)
		}
	})
}

// nothingToRunBroken is a store whose retry requests cannot be read.
type nothingToRunBroken struct{ *store.Store }

func (nothingToRunBroken) RetryRequests(context.Context) ([]store.RetryRequest, error) {
	return nil, errors.New("disk gone")
}

func TestRunKeyShowsAFailedLookup(t *testing.T) {
	t.Parallel()
	m, f := nothingToRunFocus(t, nothingToRunBroken{nothingToRunStore(t)}, "")
	press(m, "R")
	if c := f.Calls(); len(c) != 0 {
		t.Errorf("R ran %+v, want nothing", c)
	}
	if got := actStatus(m); !strings.HasPrefix(got, "✗ run g1: ") || !strings.Contains(got, "disk gone") {
		t.Errorf("status line = %q, want the failed lookup", got)
	}
}
