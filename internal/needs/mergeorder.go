package needs

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waves"
)

// MergeOrderWait returns the PR label ("#N") of the unlanded dependency whose review branch
// the PR of published task taskID targets: the PR the mill/merge-order status waits for. It
// returns "" when the task is not published, its PR targets another branch (the base branch),
// every dependency landed, or that dependency has no PR.
func MergeOrderWait(ctx context.Context, s *store.Store, taskID string) (string, error) {
	task, err := s.GetTask(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read task %s: %w", taskID, err)
	}
	if !store.IsPublished(task.Status) {
		return "", nil
	}
	br, err := s.GetBranch(ctx, taskID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("read the branch of %s: %w", taskID, err)
	}
	deps, err := s.TaskDeps(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s: %w", taskID, err)
	}
	type parent struct {
		ref string
		url string
	}
	var open []parent
	for _, d := range deps {
		p, err := s.GetTask(ctx, d)
		if err != nil {
			return "", fmt.Errorf("read dependency %s: %w", d, err)
		}
		if p.Status == store.TaskLanded || !store.IsPublished(p.Status) {
			continue
		}
		pb, err := s.GetBranch(ctx, d)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", fmt.Errorf("read the branch of %s: %w", d, err)
		}
		if pb.PublishedRef == "" {
			continue
		}
		open = append(open, parent{ref: pb.PublishedRef, url: pb.PRURL})
	}
	target := br.PublishedOnto
	if target == "" && len(open) > 0 {
		// An onto recorded before events carried it: the first unlanded parent's review branch.
		target = open[0].ref
	}
	if target == "" {
		return "", nil
	}
	for _, p := range open {
		if p.ref != target {
			continue
		}
		ref := waves.MfgPRRef("", p.url)
		if !strings.HasPrefix(ref, "#") {
			return "", nil
		}
		return ref, nil
	}
	return "", nil
}

// CIGreenLabel is the CILabel of a merge item with green CI that waits for the PR prLabel to land
// (merge order); plain "ci-green" when prLabel is "".
func CIGreenLabel(prLabel string) string {
	if prLabel == "" {
		return store.TaskCIGreen
	}
	return store.TaskCIGreen + ", waits for " + prLabel + " (merge order)"
}

// CIStatus is the task status whose colour listings draw CILabel in: store.TaskCIGreen for a
// ci-green label, also one that waits on merge order (CIGreenLabel), else CILabel itself.
func (it Item) CIStatus() string {
	if strings.HasPrefix(it.CILabel, store.TaskCIGreen+", ") {
		return store.TaskCIGreen
	}
	return it.CILabel
}
