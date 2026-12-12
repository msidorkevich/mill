package publish

import (
	"context"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// The pipeline gates a dependent the resolver changed while restacking it through
// GateAtHead; package pipeline cannot import publish, so publish hands it over.
func init() {
	pipeline.RestackGate = func(ctx context.Context, p *pipeline.Pipeline, t store.Task, br store.Branch, phase string) (gate.Result, error) {
		o := Options{Store: p.Store, Cfg: p.Cfg, Paths: p.Paths, Host: p.Host, TaskID: t.ID,
			MaxParallelGates: p.MaxParallelGates, GateSlotPoll: p.GateSlotPoll, LoadProbe: p.LoadProbe, LoadPoll: p.LoadPoll}
		return GateAtHead(ctx, o, t, br, phase)
	}
}
