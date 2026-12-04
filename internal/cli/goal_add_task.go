package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// runGoalAddTask adds the task in --file to an approved (or running, done or blocked) goal.
func runGoalAddTask(ctx context.Context, env Env, args []string) int {
	const usage = "mill goal add-task <goal> --file <task.json>"
	fs := newFlags(env, "goal add-task")
	file := fs.String("file", "", "task file (JSON); depends_on names tasks of the goal")
	id, code, ok := goalArg(env, "goal add-task", usage, fs, args)
	if !ok {
		return code
	}
	if *file == "" {
		fmt.Fprintln(env.Stderr, "mill goal add-task: --file is required")
		fmt.Fprintln(env.Stderr, "Usage: "+usage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal add-task: %v\n", err)
		return ExitError
	}
	path := *file
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	spec, err := readGoalTaskSpec(path)
	if err != nil {
		return fail(err)
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	before, err := s.GetGoal(ctx, id)
	if err != nil {
		return fail(err)
	}
	added, err := s.AddGoalTask(ctx, id, spec, cfg.CheckCmd)
	if err != nil {
		return fail(err)
	}

	fmt.Fprintf(env.Stdout, "added task %s: %s\n", added.Task.ID, added.Task.Title)
	if len(added.DependsOn) == 0 {
		fmt.Fprintln(env.Stdout, "depends on: none")
	} else {
		fmt.Fprintf(env.Stdout, "depends on: %s\n", strings.Join(added.DependsOn, ", "))
	}
	for _, w := range added.Warnings {
		fmt.Fprintf(env.Stdout, "warning: %s\n", w)
	}
	if before.Status == store.GoalDone {
		fmt.Fprintf(env.Stdout, "goal %s was done and is approved again\n", id)
	}

	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return fail(fmt.Errorf("task %s was added, but checking for a running scheduler failed: %w; run `mill run %s` if none runs", added.Task.ID, err, id))
	}
	fmt.Fprintf(env.Stdout, "\nNext: %s\n", addTaskNext(id, pid, sc, held))
	return ExitOK
}

// readGoalTaskSpec parses a task file by the taskspec rules (unknown fields rejected,
// defaults applied, every field checked) but, unlike taskspec.Load, allows depends_on: the
// store checks the dependencies against the goal.
func readGoalTaskSpec(path string) (taskspec.Spec, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return taskspec.Spec{}, fmt.Errorf("read task file: %w", err)
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var spec taskspec.Spec
	if err := dec.Decode(&spec); err != nil {
		return taskspec.Spec{}, fmt.Errorf("parse task file %s: %w", path, err)
	}
	if dec.More() {
		return taskspec.Spec{}, fmt.Errorf("parse task file %s: trailing data after the task object", path)
	}
	spec.ApplyDefaults()
	if err := spec.ValidateFields(); err != nil {
		return taskspec.Spec{}, fmt.Errorf("invalid task file %s: fix these and add it again:\n%w", path, err)
	}
	return spec, nil
}

// addTaskNext says what runs a task just added to goal, given the run lock's holder.
func addTaskNext(goal string, pid int, sc runlock.Scope, held bool) string {
	switch {
	case !held:
		return fmt.Sprintf("`mill run %s`.", goal)
	case sc.Goal == goal || (sc.Goal == "" && sc.Task == ""):
		return fmt.Sprintf("the running scheduler (pid %d) picks the task up; follow it with `mill watch`.", pid)
	case sc.Goal != "":
		return fmt.Sprintf("`mill run %s` after that scheduler ends: the running scheduler (pid %d) runs goal %s only.", goal, pid, sc.Goal)
	default:
		return fmt.Sprintf("`mill run %s` after that scheduler ends: the running scheduler (pid %d) runs task %s only.", goal, pid, sc.Task)
	}
}
