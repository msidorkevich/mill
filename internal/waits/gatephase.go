package waits

import "github.com/msidorkevich/mill/internal/store"

// GatePhase derives the phase of a running task from its stored phase and the state of its
// latest gate command (see GateStates; "" when it has none). A task stored as waiting for its
// gate is in its gate while that command runs. Every other stored phase is returned as it is.
func GatePhase(stored, gateState string) string {
	if stored == store.PhaseGateWait && gateState == store.CommandRunning {
		return store.PhaseGate
	}
	return stored
}

// GateStates maps each task with a gate command in queue (store.CommandQueue) to the state of
// the one queued last. A gate command of the repository, which has no task, is left out.
func GateStates(queue []store.Command) map[string]string {
	states, latest := map[string]string{}, map[string]int64{}
	for _, c := range queue {
		if c.Kind != store.CommandGate || c.TaskID == "" || c.ID < latest[c.TaskID] {
			continue
		}
		states[c.TaskID], latest[c.TaskID] = c.State, c.ID
	}
	return states
}
