package needs

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// KindBaseRed is a red base branch: its CI fails at the recorded head. Its Key is
// "base-red:<head sha>", so a new red head is a new item.
const KindBaseRed = "base-red"

// baseRedItem is the base-red item of the repository at opts.Root; ok is false when Root is
// empty, no base CI state is recorded or the state is not red. What names the branch, the
// short head, each failing check with its failing tests, and the run URL; it does not change
// while the head stays red. Reason lists the pending tasks the scheduler holds for the red
// base ("holds N tasks: g1/a, ...").
func baseRedItem(ctx context.Context, s *store.Store, opts Options, goals []store.Goal) (it Item, ok bool, err error) {
	if opts.Root == "" {
		return Item{}, false, nil
	}
	b, found, err := s.BaseCI(ctx, opts.Root)
	if err != nil {
		return Item{}, false, err
	}
	if !found || b.State != store.BaseCIRed {
		return Item{}, false, nil
	}
	head := b.HeadSHA
	if len(head) > 7 {
		head = head[:7]
	}
	var what strings.Builder
	fmt.Fprintf(&what, "base branch %s is red at %s", b.Branch, head)
	for _, c := range b.Checks {
		fmt.Fprintf(&what, "; failing check %s", c.Name)
		switch {
		case !c.Named:
			what.WriteString(": no test named")
		case len(c.Tests) > 0:
			tests := make([]string, len(c.Tests))
			for i, t := range c.Tests {
				tests[i] = t.Pkg + " " + t.Name
			}
			what.WriteString(": " + strings.Join(tests, ", "))
		}
	}
	if b.RunURL != "" {
		what.WriteString("; run " + b.RunURL)
	}
	var held []string
	for _, g := range goals {
		if g.Repo.Root != "" && g.Repo.Root != opts.Root {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return Item{}, false, fmt.Errorf("list the tasks of %s: %w", g.ID, err)
		}
		for _, t := range tasks {
			if t.Status == store.TaskPending && heldByRedBase(t, b.HeadSHA) {
				held = append(held, t.ID)
			}
		}
	}
	reason := ""
	if len(held) > 0 {
		noun := "tasks"
		if len(held) == 1 {
			noun = "task"
		}
		reason = fmt.Sprintf("holds %d %s: %s", len(held), noun, strings.Join(held, ", "))
	}
	return Item{Kind: KindBaseRed, What: what.String(), Reason: reason, Key: KindBaseRed + ":" + b.HeadSHA}, true, nil
}

// heldByRedBase reports whether the recorded wait of t is the red base at head: a task held for
// an older head is not held for this one.
func heldByRedBase(t store.Task, head string) bool {
	return t.Wait != nil && t.Wait.Kind == store.WaitBaseRed && t.Wait.Head == head
}
