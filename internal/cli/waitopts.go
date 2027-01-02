package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// runningOptions returns the nowrun.Options mill watch, mill needs and the dashboard read the
// Running now rows of s with: cfg's max_parallel and max_parallel_gates for why queued commands
// wait, and the waitOptions of the repository at root.
func runningOptions(s *store.Store, root string, cfg config.Config, now func() time.Time) nowrun.Options {
	return nowrun.Options{
		QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
			return s.QueuedCommandWaits(ctx, cfg.MaxParallel, cfg.MaxParallelGates)
		},
		Waits: waitOptions(s, root, cfg, now),
	}
}

// waitOptions returns the waits.Options that tell which waits of s are dead at now: cfg's
// ci_start_grace, as in needsOptions, and the trees of the repository at root ("" for none).
func waitOptions(s *store.Store, root string, cfg config.Config, now func() time.Time) waits.Options {
	return waits.Options{Now: now, CIStartGrace: cfg.CIStartGrace.Duration,
		SameTree: func(ctx context.Context, a, b string) (bool, error) { return sameTree(ctx, s, root, a, b) }}
}

// sameTree reports whether commits a and b have the same tree in the repository at root or,
// as the shared store also holds the tasks of other repositories, in the first of those that
// has both. When none has them and the root of one is gone, the commits may be that one's: it
// reports true, as nothing shows then that a wait on them is dead.
func sameTree(ctx context.Context, s *store.Store, root, a, b string) (bool, error) {
	repos, err := s.Repos(ctx)
	if err != nil {
		return false, err
	}
	var roots []string
	if root != "" {
		roots = append(roots, root)
	}
	for _, r := range repos {
		if r.Root != root {
			roots = append(roots, r.Root)
		}
	}
	var first error
	gone := false
	for _, dir := range roots {
		if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
			gone = true
			continue
		}
		same, err := sameTreeIn(ctx, dir, a, b)
		if err == nil {
			return same, nil
		}
		if first == nil {
			first = err
		}
	}
	switch {
	case ctx.Err() != nil:
		return false, ctx.Err()
	case gone:
		return true, nil
	case first == nil:
		return false, errors.New("no repository is recorded in the mill database; run `mill init` in the repository first")
	}
	return false, first
}

// sameTreeIn is sameTree in the repository at dir only.
func sameTreeIn(ctx context.Context, dir, a, b string) (bool, error) {
	treeA, err := gitx.TreeOf(ctx, dir, a)
	if err != nil {
		return false, fmt.Errorf("read the tree of %s in %s: %w; fetch the commit and retry", a, dir, err)
	}
	treeB, err := gitx.TreeOf(ctx, dir, b)
	if err != nil {
		return false, fmt.Errorf("read the tree of %s in %s: %w; fetch the commit and retry", b, dir, err)
	}
	return treeA == treeB, nil
}
