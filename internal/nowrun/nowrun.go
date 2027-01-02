// Package nowrun lists what runs now in a repository, and what waits, as one list of rows
// that mill watch, mill needs and the dashboard show alike.
package nowrun

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

// Kind is what a row shows.
type Kind string

// The kinds of rows.
const (
	KindHeader    Kind = "header"    // the header line of a group of rows; What is its text
	KindCommand   Kind = "command"   // a queued or running command of the command queue
	KindAgent     Kind = "agent"     // a queued or running agent command
	KindOperation Kind = "operation" // a claim a mill command holds on a task without a command
	KindWait      Kind = "wait"      // a task that waits, with why
)

// Row is one thing that runs now or waits. TaskID is "" for a repository command. What is the
// command kind (or, in the row after a running command, the step it is in), the agent role or
// the claiming command; State is the command state, the
// attempt ('#<n>'), the step of an operation or the status of a waiting task. CommandState is the
// state of the command of an agent row, "" in other rows. Waits is why the
// row waits, "" when it does not. Only a wait row has Wait, what its task waits on, and Dead,
// whether nothing will end that wait; the Waits of a dead one says why. Position is the place, from
// 1, of a queued command or agent row that waits only for a slot in the order they start, 0 in other rows.
// Holder is "" when this process holds the command. Busy is whether something runs on the task of a
// wait row, so the operator cannot act on it yet. Branches are the task ids a combined check probe
// merges, on its row and on the row of its step; nil for any other row.
type Row struct {
	Kind     Kind
	TaskID   string
	What     string
	State    string
	Holder   string
	Waits    string
	Dead     bool
	Wait     store.Wait
	PID      int
	Since    time.Time
	Branches []string

	CommandState string

	Position int
	Busy     bool

	commandID int64 // the command of a command or agent row, 0 in other rows and the row of a step
	step      bool  // the row is the step of the running command before it
}

// Options holds what Rows needs besides the store.
type Options struct {
	// QueuedWaits returns why each queued command waits, by command id. Callers pass a
	// closure over store.QueuedCommandWaits with the configured max_parallel_gates.
	QueuedWaits func(ctx context.Context) (map[int64]string, error)
	// Waits tell which waits of tasks are dead.
	Waits waits.Options
}

// Rows lists the command, agent, operation and wait rows of s's repository by state: what runs,
// what is queued for a slot, what waits and clears by itself, and what needs the operator. Each
// group that has rows starts with a KindHeader row.
func Rows(ctx context.Context, s *store.Store, o Options) ([]Row, error) {
	commands, err := commandRows(ctx, s, o)
	if err != nil {
		return nil, fmt.Errorf("list running now rows: commands: %w", err)
	}
	operations, err := operationRows(ctx, s)
	if err != nil {
		return nil, fmt.Errorf("list running now rows: operations: %w", err)
	}
	waiting, err := waitRows(ctx, s, o.Waits)
	if err != nil {
		return nil, fmt.Errorf("list running now rows: waits: %w", err)
	}
	var out []Row
	out = append(out, commands...)
	out = append(out, operations...)
	out = append(out, waiting...)
	out, err = arrange(ctx, s, out)
	if err != nil {
		return nil, fmt.Errorf("list running now rows: order: %w", err)
	}
	return out, nil
}

// maxStepWidth is the most runes of an operation's step a line shows, as in mill watch.
const maxStepWidth = 80

// Line is the one-line text of r at now.
func Line(r Row, now time.Time) string {
	switch r.Kind {
	case KindHeader:
		return r.What
	case KindCommand:
		task := r.TaskID
		if len(r.Branches) > 0 {
			task = strings.Join(r.Branches, ", ")
		}
		if task == "" {
			task = "repo"
		}
		line := fmt.Sprintf("%s %s  %s %s", r.What, task, r.State, Elapsed(now.Sub(r.Since)))
		if r.Position > 0 { // the header names the full class
			return fmt.Sprintf("%d. %s", r.Position, line)
		}
		if r.Holder != "" {
			line += "  holder " + r.Holder
		}
		if r.Waits != "" {
			line += "  waits: " + r.Waits
		}
		return line
	case KindAgent:
		state := "running"
		if queuedCommand(r) {
			state = store.CommandQueued
		}
		line := fmt.Sprintf("%s  %s %s  %s %s", r.TaskID, r.What, r.State, state, Elapsed(now.Sub(r.Since)))
		if r.Position > 0 { // the header names the full class
			return fmt.Sprintf("%d. %s", r.Position, line)
		}
		if queuedCommand(r) && r.Waits != "" {
			line += "  waits: " + r.Waits
		}
		return line
	case KindOperation:
		step := r.State
		if step == "" {
			step = "-"
		}
		if s := []rune(step); len(s) > maxStepWidth {
			step = string(s[:maxStepWidth-1]) + "…"
		}
		return fmt.Sprintf("%s  claimed by %s (pid %d): %s  held %s", r.TaskID, r.What, r.PID, step,
			Elapsed(now.Sub(r.Since)))
	case KindWait:
		return fmt.Sprintf("%s  %s", r.TaskID, waitLine(r))
	}
	return fmt.Sprintf("%s  %s %s", r.TaskID, r.Kind, r.State)
}

// Elapsed formats d as mill watch does: "1h02m03s", or "2m03s" under an hour.
func Elapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if h := int(d.Hours()); h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}
