package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

const wavesUsage = "Usage: mill review waves [--goal <g>] [--json]"

// reviewWavesDoc is the document of mill review waves --json.
type reviewWavesDoc struct {
	Schema string       `json:"schema"`
	Goal   string       `json:"goal,omitempty"`
	Rounds []waveRound  `json:"rounds"`
	Queued []waveQueued `json:"queued"`
}

// waveRound is one merge round: PRs that can merge once every earlier round has.
type waveRound struct {
	Round int        `json:"round"`
	Tasks []waveTask `json:"tasks"`
}

// waveTask is one open review branch of a merge round.
type waveTask struct {
	TaskID       string   `json:"task_id"`
	GoalID       string   `json:"goal_id"`
	PRURL        string   `json:"pr_url"`
	ReviewBranch string   `json:"review_branch"`
	TargetBranch string   `json:"target_branch"`
	WaitFor      []string `json:"wait_for"`
}

// waveQueued is an approved task that publishes once its parents land.
type waveQueued struct {
	TaskID string   `json:"task_id"`
	GoalID string   `json:"goal_id"`
	After  []string `json:"after"`
}

func runReviewWaves(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review waves")
	goalID := fs.String("goal", "", "list only this goal's review branches")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(env.Stderr, "mill review waves: unexpected arguments: %s\n%s\n", strings.Join(fs.Args(), " "), wavesUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review waves: %v\n", err)
		return ExitError
	}
	_, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if *goalID != "" {
		if _, err := s.GetGoal(ctx, *goalID); err != nil {
			return fail(fmt.Errorf("goal %s: %w; list the goals with `mill goal list`", *goalID, err))
		}
	}
	doc, err := reviewWaves(ctx, s, cfg.BaseBranch, *goalID)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		return encodeJSON(env, "mill review waves", doc)
	}
	printReviewWaves(env.Stdout, doc, cfg.BaseBranch)
	return ExitOK
}

// reviewWaves groups the open review branches (published tasks) into merge rounds and lists
// the queued approvals that wait for their parents to land. Rounds are computed over every
// goal; goalID, when set, limits what is listed.
func reviewWaves(ctx context.Context, s *store.Store, base, goalID string) (reviewWavesDoc, error) {
	doc := reviewWavesDoc{Schema: schemaReviewWaves, Goal: goalID, Rounds: []waveRound{}, Queued: []waveQueued{}}
	tasks, err := s.ReviewTasks(ctx)
	if err != nil {
		return doc, err
	}
	statuses := map[string]string{}
	status := func(id string) (string, error) {
		if st, ok := statuses[id]; ok {
			return st, nil
		}
		t, err := s.GetTask(ctx, id)
		if err != nil {
			return "", fmt.Errorf("read dependency %s: %w", id, err)
		}
		statuses[id] = t.Status
		return t.Status, nil
	}
	// unlanded lists a task's parents that have not landed, in dependency order.
	unlanded := func(id string) ([]string, error) {
		deps, err := s.TaskDeps(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read the dependencies of %s: %w", id, err)
		}
		out := []string{}
		for _, d := range deps {
			st, err := status(d)
			if err != nil {
				return nil, err
			}
			if st != store.TaskLanded {
				out = append(out, d)
			}
		}
		return out, nil
	}

	open := map[string]*waveTask{}
	var order []string
	for _, t := range tasks {
		statuses[t.ID] = t.Status
		if t.Status != store.TaskPublished {
			continue
		}
		w := &waveTask{TaskID: t.ID, ReviewBranch: t.PublishedRef}
		w.GoalID, _ = store.SplitTaskID(t.ID)
		if w.WaitFor, err = unlanded(t.ID); err != nil {
			return doc, err
		}
		evs, err := s.TaskEvents(ctx, t.ID)
		if err != nil {
			return doc, fmt.Errorf("read the events of %s: %w", t.ID, err)
		}
		if w.PRURL, err = hookPRURL(evs); err != nil {
			return doc, err
		}
		if w.TargetBranch, err = publishedOnto(evs); err != nil {
			return doc, err
		}
		open[t.ID] = w
		order = append(order, t.ID)
	}
	// An onto recorded before events carried it: the first unlanded parent's review branch,
	// else the base branch.
	for _, id := range order {
		w := open[id]
		if w.TargetBranch != "" {
			continue
		}
		w.TargetBranch = base
		for _, p := range w.WaitFor {
			if pw, ok := open[p]; ok && pw.ReviewBranch != "" {
				w.TargetBranch = pw.ReviewBranch
				break
			}
		}
	}

	// round(t) = 1 + max round of t's unlanded open parents; dependencies form a DAG, and
	// the visiting guard keeps a corrupt cycle from recursing forever.
	rounds := map[string]int{}
	visiting := map[string]bool{}
	var round func(id string) int
	round = func(id string) int {
		if r, ok := rounds[id]; ok {
			return r
		}
		if visiting[id] {
			return 0
		}
		visiting[id] = true
		r := 1
		for _, p := range open[id].WaitFor {
			if _, ok := open[p]; ok {
				r = max(r, round(p)+1)
			}
		}
		rounds[id] = r
		return r
	}
	for _, id := range order {
		w := open[id]
		if goalID != "" && w.GoalID != goalID {
			continue
		}
		n := round(id)
		for len(doc.Rounds) < n {
			doc.Rounds = append(doc.Rounds, waveRound{Round: len(doc.Rounds) + 1, Tasks: []waveTask{}})
		}
		doc.Rounds[n-1].Tasks = append(doc.Rounds[n-1].Tasks, *w)
	}
	// A goal filter can leave earlier rounds empty: drop them, keeping the round numbers.
	doc.Rounds = slices.DeleteFunc(doc.Rounds, func(r waveRound) bool { return len(r.Tasks) == 0 })

	approved, err := s.ApprovedTasks(ctx)
	if err != nil {
		return doc, err
	}
	for _, t := range approved {
		g, _ := store.SplitTaskID(t.ID)
		if goalID != "" && g != goalID {
			continue
		}
		after, err := unlanded(t.ID)
		if err != nil {
			return doc, err
		}
		if len(after) == 0 {
			continue
		}
		doc.Queued = append(doc.Queued, waveQueued{TaskID: t.ID, GoalID: g, After: after})
	}
	return doc, nil
}

func printReviewWaves(w io.Writer, doc reviewWavesDoc, base string) {
	if len(doc.Rounds) == 0 && len(doc.Queued) == 0 {
		fmt.Fprintln(w, "No open review branches.")
		return
	}
	pr := map[string]string{}
	for _, r := range doc.Rounds {
		for _, t := range r.Tasks {
			pr[t.TaskID] = t.PRURL
			if pr[t.TaskID] == "" {
				pr[t.TaskID] = t.ReviewBranch
			}
		}
	}
	for i, r := range doc.Rounds {
		if i > 0 {
			fmt.Fprintln(w)
		}
		if r.Round == 1 {
			fmt.Fprintln(w, "Round 1 (merge now, any order):")
		} else {
			fmt.Fprintf(w, "Round %d (after round %d; GitHub retargets to %s):\n", r.Round, r.Round-1, base)
		}
		for _, t := range r.Tasks {
			line := fmt.Sprintf("  %s  %s  into %s", t.TaskID, pr[t.TaskID], t.TargetBranch)
			if r.Round > 1 {
				var after []string
				for _, p := range t.WaitFor {
					if pr[p] == "" { // a parent outside the listed rounds
						after = append(after, p)
						continue
					}
					after = append(after, fmt.Sprintf("%s (%s)", p, pr[p]))
				}
				line += "  after " + strings.Join(after, ", ")
			}
			fmt.Fprintln(w, line)
		}
	}
	if len(doc.Queued) > 0 {
		if len(doc.Rounds) > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintln(w, "Queued approvals:")
		for _, q := range doc.Queued {
			verb := "land"
			if len(q.After) == 1 {
				verb = "lands"
			}
			fmt.Fprintf(w, "  %s: publishes after %s %s\n", q.TaskID, strings.Join(q.After, ", "), verb)
		}
	}
}

var prURLRe = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// hookPRURL is the last URL in the output of the newest successful publish or update hook
// run that printed one; "" when none did. evs are the task's events in seq order.
func hookPRURL(evs []store.Event) (string, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != hook.RunEvent {
			continue
		}
		var d struct {
			Event      string `json:"event"`
			ExitCode   int    `json:"exit_code"`
			TimedOut   bool   `json:"timed_out"`
			OutputTail string `json:"output_tail"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt %s event %d: %w", hook.RunEvent, evs[i].Seq, err)
		}
		if !slices.Contains(hookEvents, d.Event) || d.ExitCode != 0 || d.TimedOut {
			continue
		}
		if urls := prURLRe.FindAllString(d.OutputTail, -1); len(urls) > 0 {
			return strings.TrimRight(urls[len(urls)-1], ".,;:"), nil
		}
	}
	return "", nil
}

// publishedOnto is the branch the task's latest task-published event says its PR targets;
// "" when it has none or the event predates recording it.
func publishedOnto(evs []store.Event) (string, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-published" {
			continue
		}
		var d struct {
			Onto string `json:"onto"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt task-published event %d: %w", evs[i].Seq, err)
		}
		return d.Onto, nil
	}
	return "", nil
}

// stackedPRHint is the line that ends approve's and keep's text output when they published a
// PR onto another task's review branch; "" when ids holds no such task. ids are the tasks
// published or re-published during the run.
func stackedPRHint(ctx context.Context, s *store.Store, base string, ids []string) (string, error) {
	goals := map[string]bool{}
	var goal string
	for _, id := range ids {
		evs, err := s.TaskEvents(ctx, id)
		if err != nil {
			return "", fmt.Errorf("read the events of %s: %w", id, err)
		}
		onto, err := publishedOnto(evs)
		if err != nil {
			return "", fmt.Errorf("%s: %w", id, err)
		}
		if onto == "" || onto == base {
			continue
		}
		goal, _ = store.SplitTaskID(id)
		goals[goal] = true
	}
	switch {
	case len(goals) == 0:
		return "", nil
	case len(goals) == 1 && goal != "":
		return fmt.Sprintf("Stacked PRs published: see `mill review waves --goal %s` for the merge order.", goal), nil
	}
	return "Stacked PRs published: see `mill review waves` for the merge order.", nil
}
