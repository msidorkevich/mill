package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waves"
)

const wavesUsage = "Usage: mill review waves [--goal <g>] [--json]"

// reviewWavesDoc is the document of mill review waves --json.
type reviewWavesDoc struct {
	Schema string       `json:"schema"`
	Goal   string       `json:"goal,omitempty"`
	Rounds []waveRound  `json:"rounds"`
	Queued []waveQueued `json:"queued"`
}

// waveRound, waveTask and waveQueued are the merge rounds, their open review branches and the
// queued approvals of the document.
type (
	waveRound  = waves.Round
	waveTask   = waves.Task
	waveQueued = waves.Queued
)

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

// reviewWaves is the document of the merge rounds and queued approvals waves.Compute finds.
func reviewWaves(ctx context.Context, s *store.Store, base, goalID string) (reviewWavesDoc, error) {
	w, err := waves.Compute(ctx, s, base, goalID)
	if err != nil {
		return reviewWavesDoc{}, err
	}
	return reviewWavesDoc{Schema: schemaReviewWaves, Goal: goalID, Rounds: w.Rounds, Queued: w.Queued}, nil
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
			if !t.Mergeable {
				line += "  " + mfgWaitsFor(t, pr)
			} else if r.Round > 1 {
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

// mfgWaitsFor says what a stacked PR (one not targeting the base branch) waits for: "waits
// for #N (<parent>)" per unlanded parent, the parent alone when its PR number is unknown. pr
// is the PR URL (else review branch) of each listed task.
func mfgWaitsFor(t waves.Task, pr map[string]string) string {
	if len(t.WaitFor) == 0 {
		return "waits for " + t.TargetBranch
	}
	var refs []string
	for _, p := range t.WaitFor {
		ref := waves.MfgPRRef(p, pr[p])
		if strings.HasPrefix(ref, "#") {
			ref += " (" + p + ")"
		} else if ref != p {
			ref = p + " (" + ref + ")"
		}
		refs = append(refs, ref)
	}
	return "waits for " + strings.Join(refs, ", ")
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
		onto, err := waves.PublishedOnto(evs)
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
