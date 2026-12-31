package cli

import (
	"testing"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/scheduler"
)

func TestRunCommandRunsGatesOnlyWithGateDeps(t *testing.T) {
	t.Parallel()
	var with scheduler.Commands = &runCommand{gates: func() (gatecmd.Deps, error) { return gatecmd.Deps{}, nil }}
	if r, ok := with.(scheduler.GateRunner); !ok || !r.RunsGates() {
		t.Errorf("the run's command queue with gate deps does not run gate commands: %T", with)
	}
	var without scheduler.Commands = &runCommand{}
	if r, ok := without.(scheduler.GateRunner); !ok || r.RunsGates() {
		t.Errorf("the command queue without gate deps (`mill keep --watch`) reports it runs gate commands")
	}
}
