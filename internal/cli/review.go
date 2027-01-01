package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskmove"
)

const reviewUsage = "Usage: mill review [--json] | show <id> [--diff] [--json] | changes <id> (-m <text> | --file <path> | --comments <id,id> [-m <text> | --file <path>]) | comments <id> [--json] [--ignore <id,id>] | reject <id> -m <reason> | reopen <id> | approve (<id>... | --goal <g> [--no-combined] [--ci-probe]) | waves [--goal <g>] [--json]"

func runReview(ctx context.Context, env Env, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "show":
			return runReviewShow(ctx, env, args[1:])
		case "changes":
			return runReviewChanges(ctx, env, args[1:])
		case "comments":
			return runReviewComments(ctx, env, args[1:])
		case "reject":
			return runReviewReject(ctx, env, args[1:])
		case "reopen":
			return runReviewReopen(ctx, env, args[1:])
		case "approve":
			return runReviewApprove(ctx, env, args[1:])
		case "waves":
			return runReviewWaves(ctx, env, args[1:])
		}
		if !strings.HasPrefix(args[0], "-") {
			fmt.Fprintf(env.Stderr, "mill review: unknown subcommand %q\n%s\n", args[0], reviewUsage)
			return ExitUsage
		}
	}
	return runReviewList(ctx, env, args)
}

func runReviewList(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	tasks, err := s.ReviewTasks(ctx)
	if err != nil {
		return fail(err)
	}
	var approved []string
	for _, t := range tasks {
		if t.Approved && t.Status == store.TaskVerified {
			approved = append(approved, t.ID)
		}
	}
	waiting, err := cstWaitTexts(ctx, s, approved, waitOptions(s, paths.Root, cfg, env.now))
	if err != nil {
		return fail(err)
	}
	rows := []reviewRow{}
	for _, t := range tasks {
		r := reviewRow{ReviewTask: t, Status: t.Status}
		if t.Approved && t.Status == store.TaskVerified {
			r.Status = "approved"
			r.Waiting = waiting[t.ID]
		}
		published := ""
		if store.IsPublished(t.Status) {
			br, err := s.GetBranch(ctx, t.ID)
			if err != nil {
				return fail(err)
			}
			published = br.PublishedSHA
		}
		if r.CI, err = loadCI(ctx, s, t.ID, published); err != nil {
			return fail(err)
		}
		rows = append(rows, r)
	}
	if *asJSON {
		doc := reviewListDoc{schemaReviewList, rows}
		return encodeJSON(env, "mill review", doc)
	}
	if len(rows) == 0 {
		fmt.Fprintln(env.Stdout, "nothing to review")
		return ExitOK
	}
	tw := tabwriter.NewWriter(env.Stdout, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tATTEMPTS\tCOST\tTITLE\tBRANCH\tCI\tWAITING FOR")
	for _, t := range rows {
		branch := "-"
		if store.IsPublished(t.Status) && t.PublishedRef != "" {
			branch = t.PublishedRef
		}
		waiting := "-"
		if t.Status == "approved" {
			if t.Waiting != "" {
				waiting = t.Waiting
			}
		}
		// An unpublished task has no CI to show.
		ci := "-"
		if store.IsPublished(t.Status) && t.CI != nil {
			ci = t.CI.display
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%.2f\t%s\t%s\t%s\t%s\n", t.ID, t.Status, t.Attempts, t.Usage.CostUSD, t.Title, branch, ci, waiting)
	}
	tw.Flush()
	return ExitOK
}

// reviewRow is one task of `mill review`: a verified task with a queued approval has status
// approved and says what it waits for. CI is its latest recorded CI status, nil when none is.
type reviewRow struct {
	store.ReviewTask
	Status  string  `json:"status"`
	Waiting string  `json:"waiting,omitempty"`
	CI      *ciView `json:"ci"`
}

func encodeJSON(env Env, name string, v any) int {
	enc := json.NewEncoder(env.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(env.Stderr, "%s: %v\n", name, err)
		return ExitError
	}
	return ExitOK
}

type reviewEvent struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
	// lines is the text rendering of an owns-outside event, one line per file, or of a
	// verifier-out-of-scope event, one line per finding; unexported so
	// --json keeps Data as it is.
	lines []string
}

// ownsOutsideLines renders the files of an owns-outside event: "owns-outside: <file> (owned
// by <ids>)" for a file a sibling task owns, "owns-outside: <file>" otherwise. Events written
// before owners were recorded have no owners and render as unowned.
func ownsOutsideLines(files []string, owners map[string][]string) []string {
	lines := make([]string, 0, len(files))
	for _, f := range files {
		line := "owns-outside: " + f
		if ids := owners[f]; len(ids) > 0 {
			line += " (owned by " + strings.Join(ids, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

// outOfScopeLines renders a verifier-out-of-scope event: "verifier-out-of-scope: <finding>
// (owned by <ids>)" for each verifier finding about a file another task of the goal owns.
func outOfScopeLines(findings []prompt.Finding, owners map[string][]string) []string {
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		line := "verifier-out-of-scope: " + f.String()
		if ids := owners[f.File]; len(ids) > 0 {
			line += " (owned by " + strings.Join(ids, ", ") + ")"
		}
		lines = append(lines, line)
	}
	return lines
}

// reviewable loads a task and refuses one that is not verified or published.
func reviewable(ctx context.Context, s *store.Store, id, verb string) (store.Task, error) {
	return sendback.Reviewable(ctx, s, id, verb)
}

func runReviewShow(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review show")
	asJSON := fs.Bool("json", false, "print one JSON document")
	full := fs.Bool("diff", false, "print the full diff instead of the stat")
	id, code, ok := goalArg(env, "review show", "mill review show <id> [--diff] [--json]", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review show: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	v := reviewView{Schema: schemaReview, Events: []reviewEvent{}}
	if v.Task, err = reviewable(ctx, s, id, "reviewed"); err != nil {
		return fail(err)
	}
	if v.Branch, err = s.GetBranch(ctx, id); err != nil {
		return fail(err)
	}
	if v.Attempts, err = s.MaxAttemptN(ctx, id); err != nil {
		return fail(err)
	}
	if v.CI, err = loadCI(ctx, s, id, v.Branch.PublishedSHA); err != nil {
		return fail(err)
	}
	if v.Usage, err = s.TaskUsage(ctx, id); err != nil {
		return fail(err)
	}
	if v.Task.Approved {
		v.Approval = fmt.Sprintf("approved %s at attempt %d", v.Task.ApprovedAt, v.Task.ApprovedAttempt)
		if v.Task.Status == store.TaskVerified {
			waiting, err := cstWaitTexts(ctx, s, []string{id}, waitOptions(s, paths.Root, cfg, env.now))
			if err != nil {
				return fail(err)
			}
			v.Waiting = waiting[id]
		}
	}
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return fail(err)
	}
	for i := len(evs) - 1; i >= 0 && (v.Verdict == nil || v.Gate == nil); i-- {
		switch evs[i].Kind {
		case "task-verdict":
			if v.Verdict == nil {
				var d struct {
					Verdict prompt.VerifierOutput `json:"verdict"`
				}
				if err := json.Unmarshal(evs[i].Data, &d); err != nil {
					return fail(fmt.Errorf("corrupt task-verdict event %d: %w", evs[i].Seq, err))
				}
				v.Verdict = &d.Verdict
			}
		case "task-gate":
			if v.Gate == nil {
				var d struct {
					Result gate.Result `json:"result"`
				}
				if err := json.Unmarshal(evs[i].Data, &d); err != nil {
					return fail(fmt.Errorf("corrupt task-gate event %d: %w", evs[i].Seq, err))
				}
				v.Gate = &d.Result
			}
		}
	}
	if v.skipped, err = latestSkippedTests(evs); err != nil {
		return fail(fmt.Errorf("task %s: %w", id, err))
	}
	if v.hooks, err = latestHookRuns(evs); err != nil {
		return fail(fmt.Errorf("task %s: %w", id, err))
	}
	for _, e := range evs {
		switch e.Kind {
		case "gate-flaky", "gate-flaky-blocked", "owns-outside", "gate-base-failing", "verifier-out-of-scope":
			var d struct {
				Attempt  int                 `json:"attempt"`
				Files    []string            `json:"files"`
				Owners   map[string][]string `json:"owners"`
				Findings []prompt.Finding    `json:"findings"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return fail(fmt.Errorf("corrupt %s event %d: %w", e.Kind, e.Seq, err))
			}
			if d.Attempt == v.Attempts {
				ev := reviewEvent{Kind: e.Kind, Data: e.Data}
				switch e.Kind {
				case "owns-outside":
					ev.lines = ownsOutsideLines(d.Files, d.Owners)
				case "verifier-out-of-scope":
					ev.lines = outOfScopeLines(d.Findings, d.Owners)
				}
				v.Events = append(v.Events, ev)
			}
		}
	}

	v.From = v.Branch.StartSHA
	if v.From == "" {
		v.From = v.Branch.BaseSHA
	}
	if v.From == "" || v.Branch.HeadSHA == "" {
		return fail(fmt.Errorf("branch %s has no recorded start or head commit, so there is nothing to diff; run `mill task show %s`", v.Branch.Name, id))
	}
	rng := v.From + ".." + v.Branch.HeadSHA
	if v.DiffStat, err = gitx.Run(ctx, paths.Root, "diff", "--no-color", "--no-ext-diff", "--stat", rng); err != nil {
		return fail(fmt.Errorf("diff stat %s: %w", rng, err))
	}
	if *full {
		if v.Diff, err = gitx.Run(ctx, paths.Root, "diff", "--no-color", "--no-ext-diff", rng); err != nil {
			return fail(fmt.Errorf("diff %s: %w", rng, err))
		}
	}
	bc, err := pipeline.FindBaseChanges(ctx, paths.Root, cfg, v.Task, v.Branch)
	if err != nil {
		return fail(err)
	}
	v.BaseChanged = bc.Files
	if *asJSON {
		return encodeJSON(env, "mill review show", v)
	}
	printReview(env, v)
	return ExitOK
}

func printReview(env Env, v reviewView) {
	w := env.Stdout
	t := v.Task
	fmt.Fprintf(w, "%s: %s\n", t.ID, t.Title)
	fmt.Fprintf(w, "  status    %s\n", t.Status)
	fmt.Fprintf(w, "  attempts  %d\n", v.Attempts)
	fmt.Fprintf(w, "  cost      $%.2f\n", v.Usage.CostUSD)
	fmt.Fprintf(w, "  branch    %s (start %s, head %s)\n", v.Branch.Name, strx.ShortN(v.From, 10), strx.ShortN(v.Branch.HeadSHA, 10))
	if v.Branch.PublishedRef != "" {
		fmt.Fprintf(w, "  published %s\n", v.Branch.PublishedRef)
	}
	if v.Approval != "" {
		fmt.Fprintf(w, "  approval  %s\n", v.Approval)
		if v.Waiting != "" {
			fmt.Fprintf(w, "  waiting   %s\n", v.Waiting)
		}
	}
	printHookRuns(w, v.hooks)
	fmt.Fprintf(w, "\nSpec:\n  %s\n", strings.ReplaceAll(t.Spec.Spec, "\n", "\n  "))
	fmt.Fprintln(w, "\nAcceptance:")
	for _, a := range t.Acceptance {
		fmt.Fprintf(w, "  - %s\n", a)
	}
	if v.Verdict != nil {
		fmt.Fprintf(w, "\nLast verdict: %s: %s\n", v.Verdict.Verdict, v.Verdict.Summary)
		for _, f := range v.Verdict.Findings {
			fmt.Fprintf(w, "  - %s\n", strings.ReplaceAll(f.String(), "\n", "\n    "))
		}
	} else {
		fmt.Fprintln(w, "\nLast verdict: none recorded")
	}
	if v.Gate != nil {
		res := "pass"
		if !v.Gate.Passed {
			res = "fail"
		}
		fmt.Fprintf(w, "\nLast gate: %s\n", res)
		for _, c := range v.Gate.Commands {
			cr := "pass"
			if !c.Passed() {
				cr = "fail"
			}
			fmt.Fprintf(w, "  %s  %s\n", cr, c.Cmd)
		}
	} else {
		fmt.Fprintln(w, "\nLast gate: none recorded")
	}
	printCIBlock(w, v.CI)
	printSkippedTests(w, v.skipped)
	if len(v.Events) > 0 {
		fmt.Fprintf(w, "\nNotes from attempt %d:\n", v.Attempts)
		for _, e := range v.Events {
			if e.Kind == "owns-outside" || e.Kind == "verifier-out-of-scope" {
				for _, l := range e.lines {
					fmt.Fprintf(w, "  %s\n", l)
				}
				continue
			}
			fmt.Fprintf(w, "  %s: %s\n", e.Kind, string(e.Data))
		}
	}
	if len(v.BaseChanged) > 0 {
		fmt.Fprintln(w, "\nChanged on the base since this task started:")
		for _, f := range v.BaseChanged {
			fmt.Fprintf(w, "  %s\n", f)
		}
		if store.IsPublished(t.Status) {
			fmt.Fprintln(w, "Hint: `mill keep` restacks published tasks.")
		} else {
			fmt.Fprintf(w, "Hint: `mill task rebase %s`\n", t.ID)
		}
	}
	if v.Diff != "" {
		fmt.Fprintf(w, "\nDiff %s..%s:\n%s", strx.ShortN(v.From, 10), strx.ShortN(v.Branch.HeadSHA, 10), v.Diff)
		if !strings.HasSuffix(v.Diff, "\n") {
			fmt.Fprintln(w)
		}
		return
	}
	fmt.Fprintf(w, "\nDiff stat %s..%s:\n%s\n", strx.ShortN(v.From, 10), strx.ShortN(v.Branch.HeadSHA, 10), v.DiffStat)
}

var blankLines = regexp.MustCompile(`\n[ \t]*\n`)

// paragraphs splits text on blank lines into trimmed, non-empty paragraphs.
func paragraphs(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	var out []string
	for _, p := range blankLines.Split(text, -1) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func runReviewChanges(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review changes")
	msg := fs.String("m", "", "the operator's comments; blank lines separate findings")
	file := fs.String("file", "", "read the comments from this file")
	comments := fs.String("comments", "", "send these pull request comments (comma-separated ids) with every other confirmed one")
	id, code, ok := goalArg(env, "review changes", "mill review changes <id> (-m <text> | --file <path> | --comments <id,id> [-m <text> | --file <path>])", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review changes: %v\n", err)
		return ExitError
	}
	if (*msg != "" && *file != "") || (*comments == "" && *msg == "" && *file == "") {
		fmt.Fprintln(env.Stderr, "mill review changes: give the comments with exactly one of -m <text> or --file <path>, or name pull request comments with --comments <id,id> (-m or --file then add to them)")
		return ExitUsage
	}
	var commentIDList []string
	if *comments != "" {
		var err error
		if commentIDList, err = commentIDs(*comments); err != nil {
			return fail(err)
		}
	}
	text := *msg
	if *file != "" {
		b, err := os.ReadFile(absPath(env, *file))
		if err != nil {
			return fail(err)
		}
		text = string(b)
	}
	paras := paragraphs(text)
	if len(paras) == 0 && (*msg != "" || *file != "") {
		return fail(errors.New("the comments are empty; write at least one comment"))
	}
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if len(commentIDList) > 0 {
		confirm, err := commentsToConfirm(ctx, s, id, commentIDList)
		if err != nil {
			return fail(err)
		}
		// Refuse a task that cannot be sent back before confirming any comment.
		if _, err := sendback.SendBackable(ctx, s, id); err != nil {
			return fail(err)
		}
		if len(confirm) > 0 {
			if err := s.ConfirmPRComments(ctx, id, confirm, opsOrigin(env)); err != nil {
				return fail(err)
			}
		}
	}
	res, err := sendback.Send(ctx, sendback.Options{
		Store: s, TaskID: id, Notes: paras, Comments: len(commentIDList) > 0, Origin: opsOrigin(env),
		Command: "review changes", RunLock: paths.RunLock, Out: env.Stderr,
	})
	if res.Sent {
		fmt.Fprintf(env.Stdout, "Recorded %d finding(s) for %s; it is pending again.\n", res.Findings, id)
		if len(res.SentComments) > 0 {
			fmt.Fprintf(env.Stdout, "Sent PR comment(s): %s\n", strings.Join(res.SentComments, ", "))
		}
	}
	if res.ReopenedGoal != "" {
		printReopened(env, res.ReopenedGoal, res.GoalWas, "mill run %s")
	}
	if err != nil {
		return fail(err)
	}
	t := res.Task
	if store.IsPublished(t.Status) {
		fmt.Fprintf(env.Stdout, "Note: %s stays published on its remote branch until it is republished.\n", id)
	}
	fmt.Fprintf(env.Stdout, "\n%s\n", res.Next)
	return ExitOK
}

// reopenGoal sets the goal of a task that was sent back to approved when the goal is done or
// landed, so `mill run <goal>` accepts it again, and reports whether it did. Tasks without a
// goal are left alone.
func reopenGoal(ctx context.Context, env Env, s *store.Store, taskID, why, nextFmt string) (bool, error) {
	was, err := sendback.ReopenGoal(ctx, s, taskID, why)
	if err != nil || was == "" {
		return false, err
	}
	goalID, _ := store.SplitTaskID(taskID)
	printReopened(env, goalID, was, nextFmt)
	return true, nil
}

// printReopened tells the operator that goalID, which was was, is approved again.
func printReopened(env Env, goalID, was, nextFmt string) {
	fmt.Fprintf(env.Stdout, "Goal %s was %s and is reopened (approved). Next: `%s`.\n", goalID, was, fmt.Sprintf(nextFmt, goalID))
}

func runReviewReject(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review reject")
	msg := fs.String("m", "", "why the task is rejected")
	id, code, ok := goalArg(env, "review reject", "mill review reject <id> -m <reason>", fs, args)
	if !ok {
		return code
	}
	if strings.TrimSpace(*msg) == "" {
		fmt.Fprintln(env.Stderr, "mill review reject: give the reason with -m <reason>")
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review reject: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	claimer := store.NewClaimer("review reject")
	release, err := claimTasksAs(ctx, env, s, claimer, id)
	if err != nil {
		return fail(err)
	}
	defer release()
	if _, err := reviewable(ctx, s, id, "rejected"); err != nil {
		return fail(err)
	}
	recordTaskOps(ctx, env, s, "review reject", store.OpReject, id, "")
	res, err := s.RejectTask(ctx, claimer, id, "rejected: "+strings.TrimSpace(*msg))
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Stdout, "Rejected %s: blocked with reason %q.\n", id, "rejected: "+strings.TrimSpace(*msg))
	if was, err := sendback.ReopenGoal(ctx, s, id, "rejected"); err != nil {
		return fail(err)
	} else if was != "" {
		goalID, _ := store.SplitTaskID(id)
		fmt.Fprintf(env.Stdout, "Goal %s was %s and is reopened (approved).\n", goalID, was)
	}
	switch {
	case len(res.Held) == 0 && len(res.Skipped) == 0:
		fmt.Fprintln(env.Stdout, "No other task depends on it.")
	case len(res.Held) > 0:
		fmt.Fprintln(env.Stdout, "Put on hold:")
		for _, h := range res.Held {
			fmt.Fprintf(env.Stdout, "  %s\n", h)
		}
	}
	if len(res.Skipped) > 0 {
		fmt.Fprintln(env.Stdout, "Not put on hold: they were running in a live pipeline; reject them, or run `mill review reject "+id+"` again after they end:")
		for _, h := range res.Skipped {
			fmt.Fprintf(env.Stdout, "  %s\n", h)
		}
	}
	fmt.Fprintf(env.Stdout, "Next: once the cause is addressed, `mill review reopen %s` puts it back to pending and releases the tasks it holds.\n", id)
	return ExitOK
}

// runReviewReopen undoes the rejection of a task: it goes back to pending with its branch
// kept, and the tasks its rejection held are released.
func runReviewReopen(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review reopen")
	id, code, ok := goalArg(env, "review reopen", "mill review reopen <id>", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review reopen: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	release, err := claimTasks(ctx, env, s, "review reopen", id)
	if err != nil {
		return fail(err)
	}
	defer release()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	switch {
	case t.Status == store.TaskBlocked && t.HeldBy == id:
	case t.HeldBy != "":
		return fail(fmt.Errorf("task %s is %s, on hold because its dependency %s was rejected: only a rejected task is reopened; run `mill review reopen %s` to release it", id, t.Status, t.HeldBy, t.HeldBy))
	default:
		return fail(fmt.Errorf("task %s is %s, not rejected: only a rejected task is reopened; nothing was changed", id, t.Status))
	}
	recordTaskOps(ctx, env, s, "review reopen", store.OpRetry, id, "reopen")
	released, err := s.ReopenRejected(ctx, id)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Stdout, "Reopened %s: back to pending; its branch is kept and the next run starts a new attempt.\n", id)
	if len(released) > 0 {
		fmt.Fprintln(env.Stdout, "Released:")
		for _, r := range released {
			rt, err := s.GetTask(ctx, r)
			if err != nil {
				return fail(fmt.Errorf("%s is reopened and %s released, but it cannot be loaded: %w; see `mill task show %s`", id, r, err, r))
			}
			line := fmt.Sprintf("  %s: %s", r, rt.Status)
			if rt.HeldBy != "" {
				line += " (still held by the rejected " + rt.HeldBy + ")"
			}
			fmt.Fprintln(env.Stdout, line)
		}
	}
	reopened, err := reopenGoal(ctx, env, s, id, "reopened", "mill run %s")
	if err != nil {
		return fail(err)
	}
	goalID, _ := store.SplitTaskID(id)
	switch {
	case reopened:
	case goalID != "":
		fmt.Fprintf(env.Stdout, "Next: `mill run %s`.\n", goalID)
	default:
		fmt.Fprintln(env.Stdout, "Next: `mill task run --file <file> --retry`.")
	}
	return ExitOK
}

const approveUsage = "mill review approve (<id>... | --goal <g> [--no-combined] [--ci-probe])"

func runReviewApprove(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "review approve")
	goalID := fs.String("goal", "", "approve every verified or published task of this goal, dependencies first")
	noCombined := fs.Bool("no-combined", false, "skip the combined check of the verified branches before publishing")
	ciProbeFlag := fs.Bool("ci-probe", false, "with --goal: push the goal's ready tasks merged together to review/<g>/ci-probe and publish only when CI there is green")
	var ids []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		ids, args = append(ids, args[0]), args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	ids = append(ids, fs.Args()...)
	if (*goalID == "") == (len(ids) == 0) {
		fmt.Fprintln(env.Stderr, "mill review approve: give one or more task ids or --goal <g>, not both\nUsage: "+approveUsage)
		return ExitUsage
	}
	if *ciProbeFlag && *goalID == "" {
		fmt.Fprintln(env.Stderr, "mill review approve: --ci-probe needs --goal <g>\nUsage: "+approveUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill review approve: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	if *goalID != "" {
		if ids, err = goalReviewOrder(ctx, s, *goalID); err != nil {
			return fail(err)
		}
		if len(ids) == 0 {
			return fail(fmt.Errorf("goal %s has no verified or published task to approve; see `mill review`", *goalID))
		}
	}
	if *ciProbeFlag {
		if err := ciProbe(ctx, env, paths, cfg, s, *goalID); errors.Is(err, errCIProbeNotGreen) {
			return ExitError
		} else if err != nil {
			return fail(err)
		}
	}
	code := ExitOK
	if *goalID != "" && !*noCombined {
		held, err := combinedHoldBack(ctx, env, paths, cfg, s, *goalID, ids)
		if err != nil {
			return fail(err)
		}
		if len(held) > 0 {
			ids = slices.DeleteFunc(ids, func(id string) bool { return slices.Contains(held, id) })
			code = ExitError
		}
	}
	var published []string
	for _, id := range ids {
		res, err := approveClaimed(ctx, env, s, publish.Options{Store: s, Cfg: cfg, Paths: paths, TaskID: id, Out: env.Stdout, GateSlotPoll: approveGateSlotPoll})
		if err == nil && res.SHA != "" {
			published = append(published, id)
		}
		if err != nil {
			// Approving a whole goal has nothing to do for such a task; naming it is refused.
			if sha, ok := publish.AlreadyPublished(err); ok && *goalID != "" {
				fmt.Fprintf(env.Stdout, "%s: already published at %s; skipped\n", id, strx.ShortN(sha, 10))
				continue
			}
			fmt.Fprintf(env.Stderr, "mill review approve: %v\n", err)
			code = ExitError
		}
	}
	hint, err := stackedPRHint(ctx, s, cfg.BaseBranch, published)
	if err != nil {
		return fail(err)
	}
	if hint != "" {
		fmt.Fprintln(env.Stdout, hint)
	}
	return code
}

// approveClaimed claims one task for the whole of its publish (the store updates before
// and after the push and the push itself) and releases the claim when it is done. A busy
// task is refused with a *store.BusyError and left as it is.
// The claim's activity says what the approval is doing: "approve: waiting for gate" when the
// gate must be re-run at the head before the push, until the gate holds a gate slot, then
// "approve: gate"; "approve: push" otherwise.
func approveClaimed(ctx context.Context, env Env, s *store.Store, o publish.Options) (publish.Result, error) {
	c := store.NewClaimer("review approve")
	release, err := claimTasksAs(ctx, env, s, c, o.TaskID)
	if err != nil {
		return publish.Result{}, err
	}
	defer release()
	activity := func(step string) error {
		if err := setClaimActivity(s, ctx, c, o.TaskID, "approve: "+step); err != nil {
			return fmt.Errorf("%s: record step %q on its claim: %w; nothing was published", o.TaskID, step, err)
		}
		return nil
	}
	step := "push"
	// A branch that cannot be loaded is reported by the publish itself.
	if br, err := s.GetBranch(ctx, o.TaskID); err == nil && br.HeadSHA != "" && br.GateSHA != br.HeadSHA {
		step = "waiting for gate"
	}
	if err := activity(step); err != nil {
		return publish.Result{}, err
	}
	o.GateActivity = activity
	return approveOne(ctx, env, s, c, o)
}

// approveGateSlotPoll is how often an approval's gate waiting for a slot checks again; zero
// means publish.DefaultGateSlotPoll. Tests shorten it.
var approveGateSlotPoll time.Duration

// setClaimActivity records what the holder of a claim is doing. Tests replace it to make the
// update fail.
var setClaimActivity = (*store.Store).SetClaimActivity

// claimTasks claims ids for this process running the mill subcommand command, so no other
// mill command changes them meanwhile. The returned release deletes the claims and reports
// a failure to do so on stderr; call it on every exit path.
func claimTasks(ctx context.Context, env Env, s *store.Store, command string, ids ...string) (release func(), err error) {
	return claimTasksAs(ctx, env, s, store.NewClaimer(command), ids...)
}

// claimTasksAs is claimTasks for the claimer c.
func claimTasksAs(ctx context.Context, env Env, s *store.Store, c store.Claimer, ids ...string) (release func(), err error) {
	if err := s.ClaimTasks(ctx, c, ids); err != nil {
		return nil, err
	}
	return func() {
		// Release even when ctx was cancelled, or the claim would outlive the command.
		if err := s.ReleaseClaims(context.WithoutCancel(ctx), c, ids); err != nil {
			fmt.Fprintf(env.Stderr, "mill %s: %v; the claim is dropped once this process exits\n", c.Command, err)
		}
	}, nil
}

// approveOne publishes one task, or queues its approval when only an unpublished dependency
// stands in the way. A verified task that conflicts with the base branch is moved onto it and
// published (approveMoving). The result is that of the publish when it pushed a review branch,
// the zero Result otherwise. The caller holds the task's claim as c.
func approveOne(ctx context.Context, env Env, s *store.Store, c store.Claimer, o publish.Options) (publish.Result, error) {
	id := o.TaskID
	res, err := publish.Publish(ctx, o)
	if res.GateRerun != nil && err == nil {
		fmt.Fprintf(env.Stdout, "Gate re-run at the head: passed (%d command(s)).\n", len(res.GateRerun.Commands))
	}
	if err != nil {
		_, conflict := publish.BaseConflict(err)
		if _, ok := publish.ParentRefusal(err); !ok && !conflict {
			return publish.Result{}, err
		}
		t, terr := s.GetTask(ctx, id)
		if terr != nil {
			return publish.Result{}, fmt.Errorf("%v; and the task cannot be loaded to queue its approval: %w", err, terr)
		}
		if t.Status != store.TaskVerified {
			return publish.Result{}, err // the keeper restacks a published task that conflicts
		}
		n, nerr := s.MaxAttemptN(ctx, id)
		if nerr != nil {
			return publish.Result{}, fmt.Errorf("%v; and its latest attempt cannot be read to queue its approval: %w", err, nerr)
		}
		if conflict {
			return approveMoving(ctx, env, s, c, o, n, err)
		}
		wait := approvalq.WaitOf(err)
		if err := s.ApproveTask(ctx, id, n); err != nil {
			return publish.Result{}, err
		}
		if _, err := s.RecordApprovalWait(ctx, id, n, wait); err != nil {
			return publish.Result{}, fmt.Errorf("approved %s but could not record why it waits: %w; approve it again", id, err)
		}
		fmt.Fprintf(env.Stdout, "approved %s: queued; %s\n", id, wait.Text())
		return publish.Result{}, nil
	}
	if res.Empty {
		fmt.Fprintf(env.Stdout, "Landed %s without a pull request: no net change (empty).\n", id)
		return publish.Result{}, nil
	}
	verb := "Published"
	if res.Republish {
		verb = "Republished"
	}
	fmt.Fprintf(env.Stdout, "%s %s as %s on %s at %s (parent %s).\n", verb, id, res.Ref, res.Remote, strx.ShortN(res.SHA, 10), strx.ShortN(res.Parent, 10))
	publish.PrintHookReport(env.Stdout, env.Stderr, res)
	if res.PRURL == "" {
		fmt.Fprintf(env.Stdout, "\nNext: open a pull request from %s into %s.\n", res.Ref, res.Onto)
	}
	return res, nil
}

// approveMoving approves the verified task o.TaskID at attempt n, its latest, although its
// publish was refused because it conflicts with the base branch (refusal), and drains it from
// the approval queue: the drain moves it onto the base branch with the resolver and publishes
// it. It reports the task as published, landed or queued; a blocked task is an error. The
// caller holds the task's claim as c, which the drain keeps, and sets o.GateActivity.
func approveMoving(ctx context.Context, env Env, s *store.Store, c store.Claimer, o publish.Options, n int, refusal error) (publish.Result, error) {
	id := o.TaskID
	rv, err := newMoveResolver(env, "review approve", o.Paths, o.Cfg, s, env.Stdout)
	if err != nil {
		return publish.Result{}, fmt.Errorf("%v; and the resolver cannot run: %w; %s was not approved", refusal, err, id)
	}
	if err := s.ApproveTask(ctx, id, n); err != nil {
		return publish.Result{}, err
	}
	w := &claimwork.Worker{Store: s, Claimer: c, Out: env.Stdout, Cfg: o.Cfg, Paths: o.Paths, Host: rv.Pipeline.Host,
		MaxParallelGates: o.Cfg.MaxParallelGates, GateSlotPoll: o.GateSlotPoll, Who: "review approve", Verb: "rebased"}
	res, derr := approvalq.Drain(ctx, approvalq.Options{Store: s, Cfg: o.Cfg, Worker: w, TaskIDs: []string{id}, Out: env.Stdout,
		Move: func(ctx context.Context, t store.Task) error {
			// The drain claimed the task again, which cleared the activity on its claim.
			if err := o.GateActivity("move onto " + o.Cfg.BaseBranch); err != nil {
				return err
			}
			if _, err := taskmove.Move(ctx, s, o.Cfg, o.Paths, t, rv); err != nil {
				return err
			}
			return o.GateActivity("push")
		}})
	t, err := s.GetTask(context.WithoutCancel(ctx), id)
	if err != nil {
		return publish.Result{}, errors.Join(derr, err)
	}
	if derr != nil {
		return publish.Result{}, fmt.Errorf("publishing %s failed: %w; it is %s, see `mill task show %s`", id, derr, t.Status, id)
	}
	switch {
	case len(res.Published) > 0:
		br, err := s.GetBranch(ctx, id)
		if err != nil {
			return publish.Result{}, fmt.Errorf("%s is published but its branch cannot be read: %w", id, err)
		}
		p := res.Published[0]
		fmt.Fprintf(env.Stdout, "Published %s as %s on %s at %s, moved onto %s.\n", id, p.Ref, o.Cfg.Remote, strx.ShortN(p.SHA, 10), o.Cfg.BaseBranch)
		if br.PRURL == "" {
			fmt.Fprintf(env.Stdout, "\nNext: open a pull request from %s into %s.\n", p.Ref, br.PublishedOnto)
		}
		return publish.Result{Ref: p.Ref, SHA: p.SHA}, nil
	case len(res.Waiting) > 0:
		fmt.Fprintf(env.Stdout, "approved %s: queued; %s\n", id, res.Waiting[0].Reason)
		return publish.Result{}, nil
	case t.Status == store.TaskLanded:
		return publish.Result{}, nil // the drain said so
	case t.Status == store.TaskBlocked:
		return publish.Result{}, fmt.Errorf("%s is blocked: %s\nRun `mill task retry %s` to try again", id, t.Reason, id)
	}
	return publish.Result{}, fmt.Errorf("%s was not published: it is %s; see `mill task show %s`", id, t.Status, id)
}

// goalReviewOrder lists a goal's verified and published tasks, dependencies before
// dependents (plan order otherwise).
func goalReviewOrder(ctx context.Context, s *store.Store, goalID string) ([]string, error) {
	if _, err := s.GetGoal(ctx, goalID); err != nil {
		return nil, err
	}
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return nil, err
	}
	deps := map[string][]string{}
	for _, t := range tasks {
		if deps[t.ID], err = s.TaskDeps(ctx, t.ID); err != nil {
			return nil, err
		}
	}
	var out []string
	done := map[string]bool{}
	var visit func(id string)
	visit = func(id string) {
		if done[id] {
			return
		}
		done[id] = true
		for _, d := range deps[id] {
			visit(d)
		}
		out = append(out, id)
	}
	for _, t := range tasks {
		visit(t.ID)
	}
	status := map[string]string{}
	for _, t := range tasks {
		status[t.ID] = t.Status
	}
	ids := out[:0]
	for _, id := range out {
		if st := status[id]; st == store.TaskVerified || store.IsPublished(st) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}
