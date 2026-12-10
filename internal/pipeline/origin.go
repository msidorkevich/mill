package pipeline

import (
	"context"

	"github.com/msidorkevich/mill/internal/store"
)

// originKey is the context key under which WithAttemptOrigin stores the attempt origin.
type originKey struct{}

// WithAttemptOrigin returns ctx carrying origin (one of the store.Origin constants): the
// attempts the pipeline starts under it record that origin instead of store.OriginRun.
func WithAttemptOrigin(ctx context.Context, origin string) context.Context {
	return context.WithValue(ctx, originKey{}, origin)
}

// attemptOrigin returns the attempt origin carried by ctx and whether one was set; it is
// store.OriginRun when unset.
func attemptOrigin(ctx context.Context) (string, bool) {
	if o, ok := ctx.Value(originKey{}).(string); ok && o != "" {
		return o, true
	}
	return store.OriginRun, false
}

// fixerOrigin reports whether ctx carries the origin of a keeper fixer (the restack fixer or
// the CI fixer), which runs on a verified or published task.
func fixerOrigin(ctx context.Context) bool {
	o, _ := attemptOrigin(ctx)
	return o == store.OriginKeepFix || o == store.OriginKeepCIFix
}

// endStatus records the status a run of task id ends in. A fixer's run (see fixerOrigin) also
// clears the task's return_status in the same transaction.
func (p *Pipeline) endStatus(ctx context.Context, id, status, phase, reason string) error {
	if fixerOrigin(ctx) {
		return p.Store.EndFixerRun(ctx, id, status, phase, reason)
	}
	return p.Store.SetTaskStatus(ctx, id, status, phase, reason)
}

// requestChanges sends task id back to pending with the findings of attempt, not marked sent
// back (only `mill review changes` marks it). A fixer's run (see fixerOrigin) also clears the
// task's return_status in the same transaction.
func (p *Pipeline) requestChanges(ctx context.Context, id string, attempt int, findings any, reason string) error {
	if fixerOrigin(ctx) {
		return p.Store.FixerRequestChanges(ctx, id, attempt, findings, reason)
	}
	return p.Store.CheckRequestChanges(ctx, id, attempt, findings, reason)
}
