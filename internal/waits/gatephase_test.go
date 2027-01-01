package waits

import (
	"maps"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestGatePhaseFollowsTheGateCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, stored, state, want string
	}{
		{"waiting, command running", store.PhaseGateWait, store.CommandRunning, store.PhaseGate},
		{"waiting, command queued", store.PhaseGateWait, store.CommandQueued, store.PhaseGateWait},
		{"waiting, no command", store.PhaseGateWait, "", store.PhaseGateWait},
		{"load wait, command running", store.PhaseLoadWait, store.CommandRunning, store.PhaseLoadWait},
		{"implement, command running", store.PhaseImplement, store.CommandRunning, store.PhaseImplement},
		{"gate, command queued", store.PhaseGate, store.CommandQueued, store.PhaseGate},
		{"no phase, command running", "", store.CommandRunning, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := GatePhase(tc.stored, tc.state); got != tc.want {
				t.Errorf("GatePhase(%q, %q) = %q, want %q", tc.stored, tc.state, got, tc.want)
			}
		})
	}
}

func TestGatePhaseStatesAreOfTheLatestGateCommandOfEachTask(t *testing.T) {
	t.Parallel()
	got := GateStates([]store.Command{
		{ID: 4, Kind: store.CommandGate, TaskID: "g1/a", State: store.CommandQueued},
		{ID: 1, Kind: store.CommandGate, TaskID: "g1/a", State: store.CommandRunning},
		{ID: 2, Kind: store.CommandGate, TaskID: "g1/b", State: store.CommandRunning},
		{ID: 3, Kind: store.CommandCIFix, TaskID: "g1/c", State: store.CommandRunning},
		{ID: 5, Kind: store.CommandGate, State: store.CommandRunning},
	})
	want := map[string]string{"g1/a": store.CommandQueued, "g1/b": store.CommandRunning}
	if !maps.Equal(got, want) {
		t.Errorf("GateStates = %v, want %v", got, want)
	}
}
