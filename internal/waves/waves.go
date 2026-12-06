// Package waves groups the open review branches (published tasks) into merge rounds and lists
// the approved tasks queued behind parents that have not landed.
package waves

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// Doc is the merge rounds and queued approvals of the open review branches.
type Doc struct {
	Rounds []Round
	Queued []Queued
}

// Round is one merge round: PRs that can merge once every earlier round has.
type Round struct {
	Round int    `json:"round"`
	Tasks []Task `json:"tasks"`
}

// Task is one open review branch of a merge round.
type Task struct {
	TaskID       string   `json:"task_id"`
	GoalID       string   `json:"goal_id"`
	PRURL        string   `json:"pr_url"`
	ReviewBranch string   `json:"review_branch"`
	TargetBranch string   `json:"target_branch"`
	WaitFor      []string `json:"wait_for"`
	// Mergeable is true when the PR targets the base branch: every merge-first parent landed.
	// A PR that targets a parent's review branch waits for that parent.
	Mergeable bool `json:"mergeable"`
}

// Queued is an approved task that publishes once its parents land.
type Queued struct {
	TaskID string   `json:"task_id"`
	GoalID string   `json:"goal_id"`
	After  []string `json:"after"`
}

// Compute groups the open review branches (published tasks) into merge rounds and lists the
// queued approvals that wait for their parents to land. Rounds are computed over every goal;
// goalID, when set, limits what is listed. base is the branch a PR without a recorded target
// and without an open parent targets.
func Compute(ctx context.Context, s *store.Store, base, goalID string) (Doc, error) {
	doc := Doc{Rounds: []Round{}, Queued: []Queued{}}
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

	open := map[string]*Task{}
	var order []string
	for _, t := range tasks {
		statuses[t.ID] = t.Status
		if t.Status != store.TaskPublished {
			continue
		}
		w := &Task{TaskID: t.ID, ReviewBranch: t.PublishedRef}
		w.GoalID, _ = store.SplitTaskID(t.ID)
		if w.WaitFor, err = unlanded(t.ID); err != nil {
			return doc, err
		}
		evs, err := s.TaskEvents(ctx, t.ID)
		if err != nil {
			return doc, fmt.Errorf("read the events of %s: %w", t.ID, err)
		}
		if w.PRURL, err = HookPRURL(evs); err != nil {
			return doc, err
		}
		if w.TargetBranch, err = PublishedOnto(evs); err != nil {
			return doc, err
		}
		open[t.ID] = w
		order = append(order, t.ID)
	}
	// An onto recorded before events carried it: the first unlanded parent's review branch,
	// else the base branch.
	for _, id := range order {
		w := open[id]
		if w.TargetBranch == "" {
			w.TargetBranch = base
			for _, p := range w.WaitFor {
				if pw, ok := open[p]; ok && pw.ReviewBranch != "" {
					w.TargetBranch = pw.ReviewBranch
					break
				}
			}
		}
		w.Mergeable = mfgMergeable(w.TargetBranch, base)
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
			doc.Rounds = append(doc.Rounds, Round{Round: len(doc.Rounds) + 1, Tasks: []Task{}})
		}
		doc.Rounds[n-1].Tasks = append(doc.Rounds[n-1].Tasks, *w)
	}
	// A goal filter can leave earlier rounds empty: drop them, keeping the round numbers.
	doc.Rounds = slices.DeleteFunc(doc.Rounds, func(r Round) bool { return len(r.Tasks) == 0 })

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
		doc.Queued = append(doc.Queued, Queued{TaskID: t.ID, GoalID: g, After: after})
	}
	return doc, nil
}

// mfgMergeable reports whether a PR targeting target can merge now: only a PR onto the base
// branch can, since a PR onto a parent's review branch waits for that parent to land.
func mfgMergeable(target, base string) bool {
	return target == base
}

var mfgPRNumberRe = regexp.MustCompile(`/(?:pull|pulls|merge_requests|pullrequests|pr)/(\d+)`)

// PRNumber is the PR number url carries; 0 when it carries none.
func PRNumber(url string) int {
	m := mfgPRNumberRe.FindStringSubmatch(url)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0 // out of range: not a PR number
	}
	return n
}

// MfgPRRef names a PR in merge advice: "#514" when url carries a PR number, else url, else
// taskID.
func MfgPRRef(taskID, url string) string {
	if m := mfgPRNumberRe.FindStringSubmatch(url); m != nil {
		return "#" + m[1]
	}
	if url != "" {
		return url
	}
	return taskID
}

// prHookEvents are the hook events whose output can carry a task's PR URL.
var prHookEvents = []string{hook.EventPublish, hook.EventUpdate}

var prURLRe = regexp.MustCompile(`https?://[^\s"'<>()]+`)

// HookPRURL is the last URL in the output of the newest successful publish or update hook
// run that printed one; "" when none did. evs are the task's events in seq order.
func HookPRURL(evs []store.Event) (string, error) {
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
		if !slices.Contains(prHookEvents, d.Event) || d.ExitCode != 0 || d.TimedOut {
			continue
		}
		if urls := prURLRe.FindAllString(d.OutputTail, -1); len(urls) > 0 {
			return strings.TrimRight(urls[len(urls)-1], ".,;:"), nil
		}
	}
	return "", nil
}

// PublishedOnto is the branch the task's latest task-published event says its PR targets;
// "" when it has none or the event predates recording it.
func PublishedOnto(evs []store.Event) (string, error) {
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
