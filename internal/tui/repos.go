package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// The TUI lists the goals of every repository in the shared store. Commands run in the
// repository of the goal or task they act on, and worktree and log paths come from that
// repository's project.Paths; items without a recorded repository use the start repository.

// goalRoot returns the repository root recorded for goal id, "" when none is.
func (m *Model) goalRoot(id string) string {
	g, _ := m.findGoal(id)
	return g.Repo.Root
}

// taskRoot returns the repository root of task id: its own, else its goal's ("" when neither
// is recorded).
func (m *Model) taskRoot(id string) string {
	for _, ts := range m.snap.Tasks {
		for _, t := range ts {
			if t.ID == id && t.Repo.Root != "" {
				return t.Repo.Root
			}
		}
	}
	goal, _ := store.SplitTaskID(id)
	return m.goalRoot(goal)
}

// repoPaths returns the paths of the repository at root, or the start repository's when root
// is "".
func (m *Model) repoPaths(root string) project.Paths {
	if root == "" {
		return m.opts.Paths
	}
	return project.PathsAt(root)
}

// repoGone returns why the repository at root cannot be used, nil when it exists ("" is the
// start repository, which always can).
func repoGone(root string) error {
	if root == "" {
		return nil
	}
	st, err := os.Stat(root)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fmt.Errorf("repository %s no longer exists (restore it, or drop its goals)", root)
	case err != nil:
		return fmt.Errorf("cannot read repository %s: %v", root, err)
	case !st.IsDir():
		return fmt.Errorf("repository %s is not a directory (restore it, or drop its goals)", root)
	}
	return nil
}

// repoDir returns the directory commands acting on the repository at root run in, or why
// they cannot run there.
func (m *Model) repoDir(root string) (string, error) {
	if err := repoGone(root); err != nil {
		return "", err
	}
	return m.repoPaths(root).Root, nil
}

// actDir returns the directory the action verb on target runs in, for the repository at root.
// When the repository is gone it says so on the status line and ok is false: nothing runs.
func (m *Model) actDir(verb, target, root string) (dir string, ok bool) {
	dir, err := m.repoDir(root)
	if err != nil {
		if target == "" {
			m.status = fmt.Sprintf("%s: %v; nothing was run", verb, err)
		} else {
			m.status = fmt.Sprintf("%s %s: %v; nothing was run", verb, target, err)
		}
		return "", false
	}
	return dir, true
}

// taskDir is actDir for the repository of task id.
func (m *Model) taskDir(verb, id string) (string, bool) {
	return m.actDir(verb, id, m.taskRoot(id))
}

// goalDir is actDir for the repository of goal g.
func (m *Model) goalDir(verb string, g store.Goal) (string, bool) {
	return m.actDir(verb, g.ID, g.Repo.Root)
}

// repoName is how the Goals pane names the repository at root: its base name, "-" when the
// goal has no recorded repository.
func repoName(root string) string {
	if root == "" {
		return "-"
	}
	return filepath.Base(root)
}

// inRepo resolves a path the store recorded relative to the repository root of paths.
func inRepo(paths project.Paths, path string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(paths.Root, path)
}
