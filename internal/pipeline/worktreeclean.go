package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/strx"
)

// worktreeChanges splits the uncommitted changes of the worktree wt (gitignored files never
// appear) into those under one of the paths in outputs (build_outputs and ignored_paths) and
// the rest.
func worktreeChanges(ctx context.Context, wt string, outputs []string) (built, stray []gitx.StatusEntry, err error) {
	entries, err := gitx.Status(ctx, wt)
	if err != nil {
		return nil, nil, fmt.Errorf("list the uncommitted changes of worktree %s: %w; check that it is a git worktree and that git status runs there", wt, err)
	}
	for _, e := range entries {
		if underAny(e.Path, outputs) && (e.Orig == "" || underAny(e.Orig, outputs)) {
			built = append(built, e)
		} else {
			stray = append(stray, e)
		}
	}
	return built, stray, nil
}

// underAny reports whether the worktree-relative path is one of prefixes or inside one of
// them: "out/" and "out" both cover "out/a.txt", "coverage.out" covers only itself.
func underAny(path string, prefixes []string) bool {
	for _, p := range prefixes {
		p = strings.TrimSuffix(filepath.ToSlash(filepath.Clean(p)), "/")
		if p == "" || p == "." {
			continue
		}
		if path == p || strings.HasPrefix(path, p+"/") {
			return true
		}
	}
	return false
}

// changePaths lists the paths of entries, sources of renames included.
func changePaths(entries []gitx.StatusEntry) []string {
	var paths []string
	for _, e := range entries {
		if e.Orig != "" {
			paths = append(paths, e.Orig)
		}
		paths = append(paths, e.Path)
	}
	return paths
}

// worktreeRoot resolves wt and checks that git sees it as the top of its work tree, so a
// clean or reset there can never reach another directory.
func worktreeRoot(ctx context.Context, wt string) (string, error) {
	root, err := filepath.EvalSymlinks(wt)
	if err != nil {
		return "", fmt.Errorf("resolve worktree %s: %w; check that the task's worktree exists", wt, err)
	}
	top, err := gitx.Run(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("find the top of worktree %s: %w; check that it is a git worktree", wt, err)
	}
	if top, err = filepath.EvalSymlinks(top); err != nil {
		return "", fmt.Errorf("resolve the top of worktree %s: %w", wt, err)
	}
	if top != root {
		return "", fmt.Errorf("worktree %s is not the top of its git work tree (%s); refusing to clean it: recreate the task's worktree", wt, top)
	}
	return root, nil
}

// insideWorktree resolves the worktree-relative path rel under root (its directory through
// symlinks, the file itself not) and returns it when it lies strictly inside root.
func insideWorktree(root, rel string) (string, error) {
	if filepath.IsAbs(rel) {
		return "", fmt.Errorf("path %q is absolute; refusing to remove it", rel)
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	dir, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", fmt.Errorf("resolve the directory of %s: %w", p, err)
	}
	p = filepath.Join(dir, filepath.Base(p))
	r, err := filepath.Rel(root, p)
	if err != nil || r == "." || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return "", fmt.Errorf("path %s resolves to %s, outside worktree %s; refusing to remove it", rel, p, root)
	}
	return p, nil
}

// removeBuildOutputs removes the changes in entries from the worktree wt: untracked files are
// deleted, tracked ones are restored to HEAD. Every deleted path is checked to be inside wt.
func removeBuildOutputs(ctx context.Context, wt string, entries []gitx.StatusEntry) error {
	if len(entries) == 0 {
		return nil
	}
	root, err := worktreeRoot(ctx, wt)
	if err != nil {
		return err
	}
	lctx, unlock, err := gitx.LockWorktree(ctx, root)
	if err != nil {
		return err
	}
	defer unlock()
	var tracked []string
	for _, e := range entries {
		if !e.Untracked() {
			tracked = append(tracked, changePaths([]gitx.StatusEntry{e})...)
		}
	}
	if len(tracked) > 0 {
		// Unstage first: a staged new file becomes untracked and is deleted below.
		if _, err := gitx.Run(lctx, root, append([]string{"reset", "-q", "--"}, tracked...)...); err != nil {
			return fmt.Errorf("unstage build outputs %s in worktree %s: %w; reset them by hand with `git reset -- <path>` there", strings.Join(tracked, ", "), root, err)
		}
	}
	// List again: unstaging may have turned staged files into untracked ones.
	all, err := gitx.Status(lctx, root)
	if err != nil {
		return fmt.Errorf("list the uncommitted changes of worktree %s: %w; check that git status runs there", root, err)
	}
	want := map[string]bool{}
	for _, p := range changePaths(entries) {
		want[p] = true
	}
	var restore []string
	for _, e := range all {
		if !want[e.Path] {
			continue
		}
		if !e.Untracked() {
			restore = append(restore, e.Path)
			continue
		}
		p, err := insideWorktree(root, e.Path)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(p); err != nil {
			return fmt.Errorf("remove build output %s from worktree %s: %w; delete it by hand", e.Path, root, err)
		}
	}
	if len(restore) > 0 {
		if _, err := gitx.Run(lctx, root, append([]string{"checkout", "-q", "HEAD", "--"}, restore...)...); err != nil {
			return fmt.Errorf("restore build outputs %s to HEAD in worktree %s: %w; restore them by hand with `git checkout HEAD -- <path>` there", strings.Join(restore, ", "), root, err)
		}
	}
	return nil
}

// resetWorktree discards every uncommitted change of the worktree wt: it resets it to head
// and removes untracked files and directories. Gitignored files are kept (no -x).
func resetWorktree(ctx context.Context, wt, head string) error {
	root, err := worktreeRoot(ctx, wt)
	if err != nil {
		return err
	}
	if head == "" {
		head = "HEAD"
	}
	lctx, unlock, err := gitx.LockWorktree(ctx, root)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := gitx.Run(lctx, root, "reset", "-q", "--hard", head); err != nil {
		return fmt.Errorf("reset worktree %s to %s: %w; reset it by hand with `git reset --hard %s` there", root, strx.ShortN(head, 10), err, strx.ShortN(head, 10))
	}
	if _, err := gitx.Run(lctx, root, "clean", "-q", "-f", "-d"); err != nil {
		return fmt.Errorf("remove untracked files from worktree %s: %w; remove them by hand with `git clean -fd` there", root, err)
	}
	return nil
}

// cleanAfterGate inspects the worktree wt after a gate: changes under build_outputs or
// ignored_paths are removed, and any other change is returned as a finding for the
// implementer after the worktree is reset to head, the attempt's commit. No finding means the
// worktree is clean.
func (p *Pipeline) cleanAfterGate(ctx context.Context, taskID string, n int, wt, head string) ([]prompt.Finding, error) {
	outputs := append(append([]string{}, p.Cfg.BuildOutputs...), p.Cfg.IgnoredPaths...)
	built, stray, err := worktreeChanges(ctx, wt, outputs)
	if err != nil {
		return nil, fmt.Errorf("check the worktree after the gate of attempt %d: %w", n, err)
	}
	if len(stray) == 0 {
		if err := removeBuildOutputs(ctx, wt, built); err != nil {
			return nil, fmt.Errorf("remove the build outputs the gate of attempt %d left: %w", n, err)
		}
		if len(built) > 0 {
			p.logf("%s a%d gate      removed %d build output(s): %s", taskID, n, len(built), strings.Join(changePaths(built), ", "))
		}
		return nil, nil
	}
	files := changePaths(stray)
	if err := resetWorktree(ctx, wt, head); err != nil {
		return nil, fmt.Errorf("reset the worktree after the gate of attempt %d left uncommitted changes: %w", n, err)
	}
	p.logf("%s a%d gate      FAIL: the gate left uncommitted changes: %s", taskID, n, strings.Join(files, ", "))
	return []prompt.Finding{{Source: "gate", Issue: fmt.Sprintf(
		"the gate left uncommitted changes in the worktree: %s. Commit them if they belong to the change, delete them (or stop the checks from writing them), or add the path to build_outputs in .mill/config.toml if it is a build output; mill reset the worktree to the attempt's commit %s",
		strings.Join(files, ", "), strx.ShortN(head, 10))}}, nil
}

// gatePass is a gate result to store for reuse, with the tree and fingerprint it is for.
type gatePass struct {
	tree, fingerprint string
	result            gate.Result
}

// outrightPass returns the pass to store for g, or nil when g is not one to reuse: ctx is
// done, the gate failed (a pass only on a triage re-run included), or a command was skipped.
func outrightPass(ctx context.Context, tree, fingerprint string, g gate.Result) *gatePass {
	if ctx.Err() != nil || !g.Passed || slices.ContainsFunc(g.Commands, func(c gate.CmdResult) bool { return c.Skipped }) {
		return nil
	}
	return &gatePass{tree: tree, fingerprint: fingerprint, result: g}
}

// recordGatePass stores pass for reuse by a later gate of the same tree, but only when the
// worktree check after the gate found no stray changes: a gate that left them failed the
// attempt, and reusing its pass would skip that check.
func (p *Pipeline) recordGatePass(ctx context.Context, taskID string, pass *gatePass, stray []prompt.Finding) error {
	if pass == nil || len(stray) > 0 || ctx.Err() != nil {
		return nil
	}
	res, err := json.Marshal(pass.result)
	if err != nil {
		return fmt.Errorf("encode the gate result of %s: %w", taskID, err)
	}
	return p.Store.RecordGatePass(ctx, pass.tree, pass.fingerprint, taskID, res)
}

// The no-verdict reasons checkAfterVerifier returns start with one of these, so the verify
// loop can tell a verifier that changed the worktree from one that gave no answer.
const (
	verifierModifiedPrefix = "the verifier modified files: "
	verifierMovedPrefix    = "the verifier moved HEAD from "
)

// verifierChanged reports whether noVerdict says the verifier changed the worktree.
func verifierChanged(noVerdict string) bool {
	return strings.HasPrefix(noVerdict, verifierModifiedPrefix) || strings.HasPrefix(noVerdict, verifierMovedPrefix)
}

// checkAfterVerifier inspects the worktree wt after a verifier run that started at head. A
// moved HEAD or an uncommitted change outside build_outputs and ignored_paths resets the
// worktree to head and returns why the run has no verdict; changes under those paths alone
// are removed. An empty reason means the worktree is as the verifier found it.
func (p *Pipeline) checkAfterVerifier(ctx context.Context, taskID string, n int, wt, head string) (string, error) {
	now, err := gitx.RevParse(ctx, wt, "HEAD")
	if err != nil {
		return "", fmt.Errorf("read HEAD of worktree %s after the verifier of attempt %d: %w; check that it is a git worktree", wt, n, err)
	}
	outputs := append(append([]string{}, p.Cfg.BuildOutputs...), p.Cfg.IgnoredPaths...)
	built, stray, err := worktreeChanges(ctx, wt, outputs)
	if err != nil {
		return "", fmt.Errorf("check the worktree after the verifier of attempt %d: %w", n, err)
	}
	if now == head && len(stray) == 0 {
		if err := removeBuildOutputs(ctx, wt, built); err != nil {
			return "", fmt.Errorf("remove the build outputs the verifier of attempt %d left: %w", n, err)
		}
		return "", nil
	}
	files := changePaths(stray)
	if now != head {
		committed, err := gitx.Run(ctx, wt, "diff", "--name-only", "--no-renames", head, now)
		if err != nil {
			return "", fmt.Errorf("list the files the verifier of attempt %d committed (%s..%s) in worktree %s: %w", n, strx.ShortN(head, 10), strx.ShortN(now, 10), wt, err)
		}
		for _, f := range strings.Split(committed, "\n") {
			if f != "" && !slices.Contains(files, f) {
				files = append(files, f)
			}
		}
	}
	if err := resetWorktree(ctx, wt, head); err != nil {
		return "", fmt.Errorf("reset the worktree after the verifier of attempt %d changed it: %w", n, err)
	}
	list := strings.Join(files, ", ")
	if list == "" {
		list = "none"
	}
	if now != head {
		return fmt.Sprintf("%s%s to %s; files: %s; mill reset the worktree to %s", verifierMovedPrefix, strx.ShortN(head, 10), strx.ShortN(now, 10), list, strx.ShortN(head, 10)), nil
	}
	return fmt.Sprintf("%s%s; mill reset the worktree to %s", verifierModifiedPrefix, list, strx.ShortN(head, 10)), nil
}
