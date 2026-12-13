// Package joinrun decides what happens when a goal is asked to run while a mill run may
// already hold the run lock. The CLI (`mill run <goal>`) and the dashboard (R) share it.
package joinrun

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
)

// Store is what Request uses of the store. *store.Store satisfies it.
type Store interface {
	scheduler.NothingToRunReader
	RequestGoalRun(ctx context.Context, goal, runID string) (store.GoalRunRequest, error)
}

// Kind says what Request found.
type Kind int

const (
	// Free: no run holds the lock; the caller starts a run.
	Free Kind = iota
	// Covered: the holder's scope already covers the goal.
	Covered
	// TaskHeld: the holder runs a single task.
	TaskHeld
	// Requested: the holder is goal-limited; a request to take the goal up was recorded.
	Requested
	// Refused: the goal cannot run now; Reason says why. Nothing was recorded.
	Refused
	// Ending: the holder is finishing and takes no more goals. Nothing was recorded.
	Ending
)

// Outcome is the result of Request. Pid and Scope are set for every kind but Free.
type Outcome struct {
	Kind   Kind
	Pid    int
	Scope  runlock.Scope
	Reason string // Refused: the check error text or the stop line
}

// Request asks that goal run. It never starts a run itself.
func Request(ctx context.Context, s Store, paths project.Paths, goal string) (Outcome, error) {
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return Outcome{}, fmt.Errorf("read the run lock %s: %w; check that the file is readable and retry", paths.RunLock, err)
	}
	if !held {
		return Outcome{Kind: Free}, nil
	}
	out := Outcome{Pid: pid, Scope: sc}
	if sc.Task != "" {
		out.Kind = TaskHeld
		return out, nil
	}
	if sc.Covers(goal) {
		out.Kind = Covered
		return out, nil
	}
	if err := scheduler.CheckGoal(ctx, s, goal); err != nil {
		out.Kind, out.Reason = Refused, err.Error()
		return out, nil
	}
	stop, err := scheduler.NothingToRun(ctx, s, goal)
	if err != nil {
		return Outcome{}, fmt.Errorf("find out whether goal %s has anything to run: %w; see `mill goal show %s`", goal, err, goal)
	}
	if stop != nil {
		out.Kind = Refused
		out.Reason = stop.Line(fmt.Sprintf("retry it with `mill task retry %s`", stop.TaskID))
		return out, nil
	}
	if _, err := s.RequestGoalRun(ctx, goal, sc.RunID); err != nil {
		if errors.Is(err, store.ErrGoalRunClosed) {
			out.Kind = Ending
			return out, nil
		}
		return Outcome{}, err
	}
	out.Kind = Requested
	return out, nil
}

// HolderCmd names the command of the run holding the lock.
func HolderCmd(sc runlock.Scope) string {
	switch {
	case sc.Task != "":
		return "mill task run " + sc.Task
	case sc.Goal != "":
		cmd := "mill run " + sc.Goal
		if len(sc.Joined) > 0 {
			cmd += " + " + strings.Join(sc.Joined, ", ")
		}
		return cmd
	}
	return "mill run"
}

// RequestedLine tells that goal was requested from the running mill.
func RequestedLine(o Outcome, goal string) string {
	return fmt.Sprintf("goal %s requested: the running %s (pid %d) takes it up and runs it with its own goals; follow it with mill watch", goal, HolderCmd(o.Scope), o.Pid)
}

// EndingLine tells that the holder takes no more goals.
func EndingLine(o Outcome, goal string) string {
	return fmt.Sprintf("the running %s (pid %d) is finishing and takes no more goals; run mill run %s (or press R) again once it has exited", HolderCmd(o.Scope), o.Pid, goal)
}
