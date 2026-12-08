package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

const eventsUsage = "mill events [--follow] [--since <seq>] [--goal <g>] [--task <id>] [--all] [--json]"

// runEvents prints the event log as mill/event@1 JSON lines. It reads the store only; it
// takes no run lock and no claim, so it works while a scheduler runs.
func runEvents(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "events")
	follow := fs.Bool("follow", false, "keep printing events as they are appended, until interrupted")
	since := fs.Int64("since", 0, "print only the events with seq greater than this")
	goalID := fs.String("goal", "", "print only this goal's events and those of its tasks")
	taskID := fs.String("task", "", "print only this task's events")
	all := fs.Bool("all", false, "print the events of every repository in the shared store")
	fs.Bool("json", false, "accepted for symmetry; the output is always JSON lines")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if *since < 0 {
		fmt.Fprintf(env.Stderr, "mill events: --since %d is negative; pass a sequence number of 0 or more\n", *since)
		fmt.Fprintln(env.Stderr, "Usage: "+eventsUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill events: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	q := store.EventQuery{After: *since, All: *all}
	if *goalID != "" {
		g, err := s.GetGoal(ctx, *goalID)
		if err != nil {
			return fail(fmt.Errorf("%w; list the goals with `mill goal list`", err))
		}
		q.GoalID = g.ID
	}
	if *taskID != "" {
		t, err := s.GetTask(ctx, *taskID)
		if err != nil {
			return fail(fmt.Errorf("%w; list the tasks with `mill task list`", err))
		}
		q.TaskID = t.ID
	}
	w := bufio.NewWriter(env.Stdout)
	for {
		events, err := s.QueryEvents(ctx, q)
		if err != nil {
			if *follow && errors.Is(ctx.Err(), context.Canceled) {
				return ExitOK
			}
			return fail(err)
		}
		for _, ev := range events {
			if err := writeEventLine(w, ev); err != nil {
				return fail(fmt.Errorf("print event %d: %w", ev.Seq, err))
			}
			q.After = ev.Seq
		}
		if !*follow {
			return ExitOK
		}
		t := time.NewTimer(env.eventsPoll())
		select {
		case <-ctx.Done():
			t.Stop()
			return ExitOK
		case <-t.C:
		}
	}
}

// writeEventLine writes ev as one compact mill/event@1 JSON line and flushes it.
func writeEventLine(w *bufio.Writer, ev store.Event) error {
	b, err := json.Marshal(eventDoc{
		Schema: schemaEvent,
		Seq:    ev.Seq,
		At:     ev.At,
		Kind:   ev.Kind,
		GoalID: ev.GoalID,
		TaskID: ev.TaskID,
		Data:   ev.Data,
	})
	if err != nil {
		return err
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return err
	}
	return w.Flush()
}
