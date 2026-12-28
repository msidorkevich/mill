package publish

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// PublishedUpToDate reports whether the commit published for t (br.PublishedSHA) has the tree
// and the parent that Publish would build now: the net change of t on the stack's parent. It
// fetches nothing: the base tip is the remote's base branch as last fetched. Whatever cannot be
// read is an error; it is never reported as up to date.
func PublishedUpToDate(ctx context.Context, o Options, t store.Task, br store.Branch) (bool, error) {
	id, root := t.ID, o.Paths.Root
	if br.PublishedSHA == "" {
		return false, nil
	}
	if br.HeadSHA == "" {
		return false, fmt.Errorf("task %s has no recorded head commit, so what publish would build is unknown; run `mill task show %s`", id, id)
	}
	baseTip, err := freshBaseTip(ctx, root, o.Cfg, o.baseTip)
	if err != nil {
		return false, err
	}
	st, err := stackOf(ctx, o.Store, o.Cfg, root, t, br, baseTip)
	if err != nil {
		return false, fmt.Errorf("read the stack of %s to compare it with its published commit: %w", id, err)
	}
	tree, err := ownTree(ctx, root, o.Cfg, id, br, st)
	if err != nil {
		return false, fmt.Errorf("build the tree publish would build for %s: %w", id, err)
	}
	return publishedMatches(ctx, root, id, br, tree, st.parentSHA)
}

// publishedMatches reports whether the published commit of br has tree and parent parentSHA.
// It is the comparison behind Publish's "already published with no new changes" refusal.
func publishedMatches(ctx context.Context, root, id string, br store.Branch, tree, parentSHA string) (bool, error) {
	pubTree, err := gitx.TreeOf(ctx, root, br.PublishedSHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of the published commit %s of %s: %w; fetch it, or publish %s again to replace it", strx.Short(br.PublishedSHA), id, err, id)
	}
	pubParent, err := gitx.RevParse(ctx, root, br.PublishedSHA+"^")
	if err != nil {
		return false, fmt.Errorf("read the parent of the published commit %s of %s: %w; fetch it, or publish %s again to replace it", strx.Short(br.PublishedSHA), id, err, id)
	}
	return pubTree == tree && pubParent == parentSHA, nil
}
