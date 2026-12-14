package tui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestTasksPaneShowsTheLoadAGateWaitsFor(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	why := "waiting for load (9.50 > gate_max_load 2)"
	if err := s.SetTaskStatus(context.Background(), "g1/a", store.TaskRunning, store.PhaseLoadWait, why); err != nil {
		t.Fatal(err)
	}
	want := "▸ " + why + " 6m00s"
	if row := tcaRow(t, s, now.Add(6*time.Minute), "a"); !strings.Contains(row, want) {
		t.Errorf("row of a = %q, want %q", row, want)
	}
}
