package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const goalAddTaskUsage = "mill goal add-task <goal> --file <task.json>"

// runGoalAddTask adds one task, read from a task file that may name dependencies in the same
// goal, to an approved, running, done or blocked goal.
func runGoalAddTask(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "goal add-task")
	file := fs.String("file", "", "task file (JSON); depends_on may name tasks of the goal")
	goalID, code, ok := goalArg(env, "goal add-task", goalAddTaskUsage, fs, args)
	if !ok {
		return code
	}
	if *file == "" {
		fmt.Fprintln(env.Stderr, "mill goal add-task: --file is required")
		fmt.Fprintln(env.Stderr, "Usage: "+goalAddTaskUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal add-task: %v\n", err)
		return ExitError
	}
	data, err := os.ReadFile(absPath(env, *file))
	if err != nil {
		return fail(err)
	}
	spec, err := parseAddedTask(data)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill goal add-task: %s is not a valid task:\n", *file)
		problems(env.Stderr, "", err)
		fmt.Fprintf(env.Stderr, "Fix the problems and run `mill goal add-task %s --file %s` again. No task was added.\n", goalID, *file)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	before, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return fail(err)
	}
	added, err := s.AddGoalTask(ctx, goalID, spec, cfg.CheckCmd, planToolchain(paths.Root, cfg))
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
		fmt.Fprintf(env.Stdout, "goal %s moved from done back to approved\n", goalID)
	}
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return fail(fmt.Errorf("task %s is added, but probing the run lock failed: %w; run `mill run %s` if no scheduler runs this goal", added.Task.ID, err, goalID))
	}
	fmt.Fprintln(env.Stdout, addTaskNextLine(goalID, pid, sc, held))
	return ExitOK
}

// parseAddedTask decodes a task file with the task file rules (unknown fields rejected,
// defaults applied, fields validated) but allows depends_on, which AddGoalTask checks against
// the goal.
func parseAddedTask(data []byte) (taskspec.Spec, error) {
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	var spec taskspec.Spec
	if err := dec.Decode(&spec); err != nil {
		return spec, fmt.Errorf("parse task: %w", err)
	}
	if dec.More() {
		return spec, errors.New("parse task: trailing data after the task object")
	}
	spec.ApplyDefaults()
	return spec, spec.ValidateFields()
}

// addTaskNextLine says how the task added to goal gets run, given the scheduler (pid, scope
// sc) holding the run lock, if held.
func addTaskNextLine(goal string, pid int, sc runlock.Scope, held bool) string {
	switch {
	case !held:
		return fmt.Sprintf("Next: `mill run %s`", goal)
	case sc.Goal == goal || (sc.Goal == "" && sc.Task == ""):
		return fmt.Sprintf("Next: the running scheduler (pid %d) picks the task up; follow it with `mill watch`", pid)
	case sc.Goal != "":
		return fmt.Sprintf("Next: `mill run %s` after that scheduler ends (pid %d, running goal %s only)", goal, pid, sc.Goal)
	}
	return fmt.Sprintf("Next: `mill run %s` after that scheduler ends (pid %d, running task %s only)", goal, pid, sc.Task)
}
