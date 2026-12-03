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
