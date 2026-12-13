package publish

import (
	"context"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
)

// RestackGate runs the gate of dependent t at br's head in phase through GateAtHead, with
// options built from pipeline p. It is the pipeline's RestackGate: the pipeline gates a
// dependent the resolver changed while restacking it with it (package pipeline cannot
// import publish).
func RestackGate(ctx context.Context, p *pipeline.Pipeline, t store.Task, br store.Branch, phase string) (gate.Result, error) {
	o := Options{Store: p.Store, Cfg: p.Cfg, Paths: p.Paths, Host: p.Host, TaskID: t.ID,
		MaxParallelGates: p.MaxParallelGates, GateSlotPoll: p.GateSlotPoll, LoadProbe: p.LoadProbe, LoadPoll: p.LoadPoll}
	return GateAtHead(ctx, o, t, br, phase)
}
