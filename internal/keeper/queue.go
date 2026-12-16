package keeper

import (
	"bytes"
	"context"
	"io"
	"regexp"

	"github.com/msidorkevich/mill/internal/approvalq"
)

// QueuePublished is a queued approval the pass published.
type QueuePublished = approvalq.Published

// QueueWaiting is a queued approval that still waits for a dependency, and why.
type QueueWaiting = approvalq.Waiting

// Queue is what the pass did with the approval queue.
type Queue = approvalq.Result

// queue drains the approval queue through approvalq: it publishes the approved verified
// tasks, dependencies first (with publish = "auto" approving the verified ones first), and
// records the ones a dependency holds back. With a Pipeline, a task whose publish conflicts
// with the base branch is moved onto it, resolving the conflict (moveQueued).
func (k *keeper) queue(ctx context.Context) error {
	var out io.Writer
	var lw *waitingLines
	if k.Out != nil {
		lw = &waitingLines{w: k.Out}
		out = lw
	}
	o := approvalq.Options{Store: k.Store, Cfg: k.Cfg, Worker: k.claims(), Goal: k.Goal, Out: out}
	if k.Pipeline != nil {
		o.Move = k.moveQueued
	}
	res, err := approvalq.Drain(ctx, o)
	if lw != nil {
		if ferr := lw.flush(); ferr != nil && err == nil {
			err = ferr
		}
	}
	k.res.Queue.Published = append(k.res.Queue.Published, res.Published...)
	k.res.Queue.Waiting = append(k.res.Queue.Waiting, res.Waiting...)
	return err
}

// waitingRe matches the drain's line for an approval that stays queued: a dependency holds it
// back, or its conflict with the base branch waits for an agent slot.
var waitingRe = regexp.MustCompile(`^(\S+): approved, ((?:publishes|conflicts with the base branch and waits) .*)$`)

// waitingLines passes the drain's log through to w, writing its waiting lines as
// "<id>: approved, waiting: <reason>".
type waitingLines struct {
	w   io.Writer
	buf []byte
}

func (l *waitingLines) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		line := l.buf[:i]
		if m := waitingRe.FindSubmatch(line); m != nil {
			line = []byte(string(m[1]) + ": approved, waiting: " + string(m[2]))
		}
		if _, err := l.w.Write(append(line, '\n')); err != nil {
			return len(p), err
		}
		l.buf = l.buf[i+1:]
	}
}

// flush writes a trailing partial line.
func (l *waitingLines) flush() error {
	if len(l.buf) == 0 {
		return nil
	}
	_, err := l.w.Write(l.buf)
	l.buf = nil
	return err
}
