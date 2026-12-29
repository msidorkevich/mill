package reach

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/shellcmd"
)

// changedFilesEnv tells ci_reach_cmd which file lists the changed paths (the variable gate
// commands get too).
const changedFilesEnv = "MILL_GATE_CHANGED_FILES"

// baseEnvAllow lists the variables of mill's own environment that ci_reach_cmd keeps, the same
// base set gate commands keep; env_allow adds more.
var baseEnvAllow = []string{"PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "TERM", "LANG", "LC_ALL", "LC_CTYPE"}

// cmdTimeout bounds one run of ci_reach_cmd.
var cmdTimeout = 2 * time.Minute

// cmdAfter starts the timeout of ci_reach_cmd; nil means time.After. Tests set it to time the
// command out at a moment they choose.
var cmdAfter func(time.Duration) <-chan time.Time

// Result says which code a change reaches.
type Result struct {
	// DocsOnly is set when every changed path is a .md file or lies under docs/.
	DocsOnly bool
	// Everything is set when ci_reach_cmd printed ./...
	Everything bool
	// Unknown is set when mill cannot tell what the change reaches: no ci_reach_cmd.
	Unknown bool
	// Packages are the entries ci_reach_cmd printed, split on whitespace.
	Packages []string
}

// Reaches reports whether the change reaches pkg, an import path or a path relative to the
// repository. It is false for a docs-only change and for an unknown reach.
func (r Result) Reaches(pkg string) bool {
	if r.DocsOnly || r.Unknown {
		return false
	}
	if r.Everything {
		return true
	}
	pkg = strings.TrimPrefix(pkg, "./")
	for _, p := range r.Packages {
		p = strings.TrimPrefix(p, "./")
		if p != "" && (pkg == p || strings.HasSuffix(pkg, "/"+p)) {
			return true
		}
	}
	return false
}

func docsPath(p string) bool {
	return strings.HasSuffix(p, ".md") || strings.HasPrefix(p, "docs/")
}

// Reach finds what the change parent..head reaches. A docs-only change reaches nothing. For
// other changes the answer comes only from cfg.CIReachCmd, run in a detached worktree at head;
// without one the result is Unknown. An error means the reach could not be decided.
func Reach(ctx context.Context, cfg *config.Config, dir, parent, head string) (Result, error) {
	paths, err := gitx.ChangedPaths(ctx, dir, parent, head)
	if err != nil {
		return Result{}, fmt.Errorf("list the paths changed between %s and %s: %w; check that both exist in %s", parent, head, err, dir)
	}
	return ReachPaths(ctx, cfg, dir, head, paths)
}

// ReachPaths finds what the given paths reach at head. A list of only docs paths reaches
// nothing. For other paths the answer comes only from cfg.CIReachCmd, run with exactly these
// paths in a detached worktree of dir at head; without one the result is Unknown. An error
// means the reach could not be decided.
func ReachPaths(ctx context.Context, cfg *config.Config, dir, head string, paths []string) (Result, error) {
	docs := len(paths) > 0
	for _, p := range paths {
		if !docsPath(p) {
			docs = false
			break
		}
	}
	if docs {
		return Result{DocsOnly: true}, nil
	}
	if strings.TrimSpace(cfg.CIReachCmd) == "" {
		return Result{Unknown: true}, nil
	}
	out, err := runCmd(ctx, cfg, dir, head, paths)
	if err != nil {
		return Result{}, err
	}
	var res Result
	// Entries are separated by any whitespace: one per line, or several on a line as
	// scripts/gate-pkgs.sh prints them.
	for _, entry := range strings.Fields(out) {
		if entry == "./..." {
			res.Everything = true
		}
		res.Packages = append(res.Packages, entry)
	}
	if len(res.Packages) == 0 {
		return Result{}, fmt.Errorf("ci_reach_cmd %q printed nothing; make it print the packages the change reaches, or ./...", cfg.CIReachCmd)
	}
	return res, nil
}

// OwnPaths turns owned globs into the path prefixes they cover: each glob is cut at its first
// wildcard (internal/foo/** becomes internal/foo/, a/*.go becomes a/). Duplicates are removed
// and the order of first appearance is kept.
func OwnPaths(owns []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, o := range owns {
		if i := strings.IndexAny(o, "*?["); i >= 0 {
			o = o[:i]
		}
		if seen[o] {
			continue
		}
		seen[o] = true
		out = append(out, o)
	}
	return out
}

// runCmd runs ci_reach_cmd in a temporary detached worktree of dir at head and returns its stdout.
func runCmd(ctx context.Context, cfg *config.Config, dir, head string, paths []string) (string, error) {
	tmp, err := os.MkdirTemp("", "mill-reach-")
	if err != nil {
		return "", fmt.Errorf("create a temporary directory for ci_reach_cmd: %w; check the free space and TMPDIR", err)
	}
	defer os.RemoveAll(tmp)
	list := filepath.Join(tmp, "changed-files.txt")
	if err := os.WriteFile(list, []byte(strings.Join(paths, "\n")+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("write the changed paths for ci_reach_cmd: %w; check the free space and TMPDIR", err)
	}
	wt := filepath.Join(tmp, "tree")
	if _, err := gitx.Run(ctx, dir, "worktree", "add", "--detach", wt, head); err != nil {
		return "", fmt.Errorf("check out %s for ci_reach_cmd: %w; check that it exists in %s", head, err, dir)
	}
	defer func() {
		// os.RemoveAll of tmp follows; this only drops the worktree's administrative entry.
		_, _ = gitx.Run(context.WithoutCancel(ctx), dir, "worktree", "remove", "--force", wt)
	}()

	allow := map[string]bool{}
	for _, k := range append(append([]string{}, baseEnvAllow...), cfg.EnvAllow...) {
		allow[k] = true
	}
	env := []string{}
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if ok && allow[k] && k != changedFilesEnv {
			env = append(env, kv)
		}
	}
	env = append(env, cfg.GateEnv...)
	env = append(env, changedFilesEnv+"="+list)

	var stdout, stderr bytes.Buffer
	res := shellcmd.Run(ctx, shellcmd.Spec{
		Argv:      shellcmd.Shell(cfg.CIReachCmd),
		Dir:       wt,
		Env:       env,
		Stdout:    &stdout,
		Stderr:    &stderr,
		Timeout:   cmdTimeout,
		After:     cmdAfter,
		WaitDelay: 5 * time.Second,
	})
	switch {
	case res.TimedOut:
		return "", fmt.Errorf("ci_reach_cmd %q timed out after %s; make it faster", cfg.CIReachCmd, cmdTimeout)
	case res.Canceled:
		return "", fmt.Errorf("ci_reach_cmd %q was interrupted: %w", cfg.CIReachCmd, ctx.Err())
	case res.Err != nil:
		return "", fmt.Errorf("ci_reach_cmd %q failed: %w: %s; fix the command", cfg.CIReachCmd, res.Err, strings.TrimSpace(stderr.String()))
	case res.ExitCode != 0:
		return "", fmt.Errorf("ci_reach_cmd %q failed: exit status %d: %s; fix the command", cfg.CIReachCmd, res.ExitCode, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), nil
}
