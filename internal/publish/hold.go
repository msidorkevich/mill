package publish

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// PhaseRebase is the gate phase of `mill task rebase`, the only one in which a flaky gate
// passes.
const PhaseRebase = "rebase"

// FlakyGateError is a gate of GateAtHead that passed only because its failures passed on a
// re-run. It is neither a pass nor a failed gate: the task is held (Hold) until the flaky
// tests are fixed.
type FlakyGateError struct {
	TaskID   string
	Phase    string // the gate's phase: publish, sync or keeper
	Head     string // the branch head it ran at
	Commands []string
	Tests    map[string][]string // per command whose flaky tests are known
	Goals    []string            // the goals that fix them; none when the fix could not be proposed
	Reason   string              // why the task is held
}

func (e *FlakyGateError) Error() string {
	return fmt.Sprintf("the %s gate of %s was flaky at %s: %s", e.Phase, e.TaskID, short(e.Head), e.Reason)
}

// Hold blocks the task as a restack block, from the status from (verified or published), and
// marks its head as flaky, so that it keeps its approval and published commit and no pass
// gates that head again. Sync and keep call it through claimwork.Worker.Hold.
func (e *FlakyGateError) Hold(ctx context.Context, s *store.Store, from string) error {
	n, err := s.MaxAttemptN(ctx, e.TaskID)
	if err != nil {
		return fmt.Errorf("read the latest attempt of %s to hold it for its flaky gate: %w", e.TaskID, err)
	}
	d := store.GateFlakyBlockedData{Attempt: n, Commands: e.Commands, Tests: e.Tests, Goals: e.Goals, Phase: e.Phase, Head: e.Head}
	if d.Tests == nil {
		d.Tests = map[string][]string{}
	}
	if d.Goals == nil {
		d.Goals = []string{}
	}
	return s.HoldFlaky(ctx, e.TaskID, from, e.Reason, d)
}

// FlakyHeld reports whether err is a refusal because the gate was flaky. The publish already
// held the task, for reason: blocking it again would lose the status it gets back later.
func FlakyHeld(err error) (reason string, ok bool) {
	var re *RefusedError
	if errors.As(err, &re) && re.Held != nil {
		return re.Held.Reason, true
	}
	return "", false
}
