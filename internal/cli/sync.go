package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskmove"
)

func runSync(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "sync")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill sync: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if hookEnvPreflight(env, "sync", cfg) {
		return ExitError
	}
	h, err := selectGateHost(env, paths, cfg)
	if err != nil {
		return fail(err)
	}
	if goals, err := syncGoals(ctx, s); err != nil {
		fmt.Fprintf(env.Stderr, "mill sync: the %s intervention was not recorded, the command still runs: %v\n", store.OpSync, err)
	} else if err := recordOps(ctx, env, s, store.OpSync, goals, "", ""); err != nil {
		fmt.Fprintf(env.Stderr, "mill sync: %v\n", err)
	}

	// With --json, stdout holds only the document; progress goes nowhere.
	// No run lock: the syncer claims each task it changes and skips busy ones.
	// The sync and its pipeline write progress from several goroutines.
	var out io.Writer
	pout := &lockedWriter{w: io.Discard}
	if !*asJSON {
		pout.w = env.Stdout
		out = pout
	}
	// The resolver runs on a conflict of a restack or of a queued task's publish, as under
	// `mill keep`. Its pipeline is built at the first conflict: a plain sync needs no runner.
	resolver := sync.OnceValues(func() (*taskmove.Resolver, error) {
		return newMoveResolver(env, "sync", paths, cfg, s, pout)
	})
	res, err := syncer.Sync(ctx, syncer.Options{Store: s, Cfg: cfg, Paths: paths, Host: h, Out: out, Stderr: env.Stderr, Home: env.Home, MaxParallelGates: cfg.MaxParallelGates,
		NewPipeline: func() (*pipeline.Pipeline, error) {
			rv, err := resolver()
			if err != nil {
				return nil, err
			}
			return rv.Pipeline, nil
		},
		ResolveOrigin: store.OriginResolve, DrainQueue: true, Sleep: env.FetchSleep,
		DrainMove: func(ctx context.Context, t store.Task) error {
			rv, err := resolver()
			if err != nil {
				return err
			}
			_, err = taskmove.Move(ctx, s, cfg, paths, t, rv)
			return err
		}})
	if err != nil {
		return fail(err)
	}
	// A fix goal the sync landed releases the tasks held for its flake; with --json, its lines
	// go to stderr.
	rout := io.Writer(pout)
	if *asJSON {
		rout = env.Stderr
	}
	if err := retryLandedFlakyHolds(ctx, env, s, cfg, paths, "sync", rout); err != nil {
		return fail(err)
	}
	if *asJSON {
		if code := encodeJSON(env, "mill sync", syncDoc{schemaSync, res}); code != ExitOK || len(res.Busy) == 0 {
			return code
		}
		return ExitError
	}
	printSync(env.Stdout, res)
	return syncExit(res)
}

// syncExit is the exit code of a printed sync: a busy task fails it; a waiting task does not,
// the next sync retries it.
func syncExit(res syncer.Result) int {
	if len(res.Busy) > 0 {
		return ExitError
	}
	return ExitOK
}

// syncGoals lists the goals a sync acts on: those with a published task, a task that ended
// verified or blocked without landing, or a failed, pending or running task with a published
// commit (its merge is detected too). Only the command records them, never the reconcile code
// the keeper and the watch share.
func syncGoals(ctx context.Context, s *store.Store) ([]string, error) {
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the goals: %w", err)
	}
	var out []string
	for _, g := range goals {
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s: %w", g.ID, err)
		}
		for _, t := range tasks {
			acts, err := syncActsOn(ctx, s, t)
			if err != nil {
				return nil, err
			}
			if acts {
				out = append(out, g.ID)
				break
			}
		}
	}
	return out, nil
}

// syncActsOn reports whether a sync acts on task t: it is published, verified or blocked, or
// failed, pending or running with a published commit.
func syncActsOn(ctx context.Context, s *store.Store, t store.Task) (bool, error) {
	if store.IsPublished(t.Status) {
		return true, nil
	}
	switch t.Status {
	case store.TaskVerified, store.TaskBlocked:
		return true, nil
	case store.TaskFailed, store.TaskPending, store.TaskRunning:
	default:
		return false, nil
	}
	br, err := s.GetBranch(ctx, t.ID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load the branch of %s: %w", t.ID, err)
	}
	return br.PublishedSHA != "", nil
}

func printSync(w io.Writer, r syncer.Result) {
	fmt.Fprintf(w, "\nSynced with %s/%s at %s.\n", r.Remote, r.BaseBranch, strx.ShortN(r.BaseSHA, 10))
	if len(r.Landed)+len(r.Restacked)+len(r.Republished)+len(r.NeedsRepublish)+len(r.Blocked)+len(r.Waiting)+len(r.GoalsLanded)+len(r.Cleaned)+len(r.NotCleaned)+len(r.Busy)+len(r.Conflicting)+len(r.CI)+len(r.Queue.Published)+len(r.Queue.Waiting) == 0 {
		fmt.Fprintln(w, "Nothing changed.")
		return
	}
	if len(r.Landed) > 0 {
		fmt.Fprintln(w, "Landed:")
		for _, l := range r.Landed {
			if l.Note != "" {
				fmt.Fprintf(w, "  %s  %s in %s: %s\n", l.TaskID, l.Method, strx.ShortN(l.Commit, 10), l.Note)
				continue
			}
			fmt.Fprintf(w, "  %s  %s in %s\n", l.TaskID, l.Method, strx.ShortN(l.Commit, 10))
		}
	}
	if len(r.Restacked) > 0 {
		fmt.Fprintln(w, "Restacked:")
		for _, x := range r.Restacked {
			fmt.Fprintf(w, "  %s  onto %s (%s)\n", x.TaskID, x.Onto, strx.ShortN(x.OntoSHA, 10))
		}
	}
	if len(r.Republished) > 0 {
		fmt.Fprintln(w, "Republished:")
		for _, p := range r.Republished {
			fmt.Fprintf(w, "  %s  %s at %s%s\n", p.TaskID, p.Ref, strx.ShortN(p.SHA, 10), newPRNote(p))
		}
	}
	if len(r.NeedsRepublish) > 0 {
		fmt.Fprintln(w, "Needs re-publishing after its parent (restacked; the review branch still shows the old commit):")
		for _, n := range r.NeedsRepublish {
			after := n.After
			if after == "" {
				after = "<parent>"
			}
			fmt.Fprintf(w, "  %s  after %s: run `mill review approve %s`, then `mill sync`\n", n.TaskID, after, after)
		}
	}
	for _, p := range r.Queue.Published {
		fmt.Fprintf(w, "Published from the queue: %s as %s at %s\n", p.TaskID, p.Ref, strx.ShortN(p.SHA, 10))
	}
	for _, q := range r.Queue.Waiting {
		fmt.Fprintf(w, "Queued: %s — %s\n", q.TaskID, q.Reason)
	}
	if len(r.Blocked) > 0 {
		fmt.Fprintln(w, "Blocked:")
		for _, b := range r.Blocked {
			fmt.Fprintf(w, "  %s  %s\n", b.TaskID, strings.ReplaceAll(b.Reason, "\n", "\n    "))
		}
	}
	// A waiting task is not blocked: the next sync retries it, so it never fails the command.
	for _, x := range r.Waiting {
		reason := strings.TrimPrefix(x.Reason, "waiting to restack: ")
		fmt.Fprintf(w, "waiting to restack: %s (%s)\n", x.TaskID, reason)
	}
	if len(r.GoalsLanded) > 0 {
		fmt.Fprintf(w, "Goals landed: %s\n", strings.Join(r.GoalsLanded, ", "))
	}
	if len(r.Cleaned) > 0 {
		fmt.Fprintln(w, "Cleaned up:")
		for _, c := range r.Cleaned {
			var parts []string
			if c.Worktree != "" {
				parts = append(parts, "worktree "+c.Worktree)
			}
			if c.Branch != "" {
				parts = append(parts, "branch "+c.Branch)
			}
			if c.RemoteBranch != "" {
				parts = append(parts, r.Remote+"/"+c.RemoteBranch)
			}
			fmt.Fprintf(w, "  %s  %s\n", c.TaskID, strings.Join(parts, ", "))
		}
	}
	if len(r.NotCleaned) > 0 {
		fmt.Fprintln(w, "Not cleaned up (run `mill clean` once resolved):")
		for _, n := range r.NotCleaned {
			id := n.TaskID
			if id == "" {
				id = "-"
			}
			fmt.Fprintf(w, "  %s  %s\n", id, n.Reason)
		}
	}
	printConflicting(w, r.Conflicting)
	printCI(w, r.CI)
	printBusy(w, r.Busy, "mill sync")
	if len(r.Blocked) > 0 {
		fmt.Fprintln(w, "\nNext: inspect blocked tasks with `mill task show <id>`.")
	}
}

// printConflicting lists the published tasks that conflict with the moved base branch. A sync
// plans no restack for them; the command each carries (`mill keep`) restacks them, since
// `mill task rebase` refuses published tasks.
func printConflicting(w io.Writer, conflicts []syncer.BaseConflict) {
	if len(conflicts) == 0 {
		return
	}
	fmt.Fprintln(w, "Conflicts with the base branch (no restack planned):")
	for _, c := range conflicts {
		cmd := c.Command
		if cmd == "" {
			cmd = "mill keep"
		}
		fmt.Fprintf(w, "  %s  conflicts with %s in %s: run `%s`\n", c.TaskID, c.Base, strings.Join(c.Files, ", "), cmd)
	}
}

// printCI lists the CI status changes of a sync or keep pass.
func printCI(w io.Writer, changes []cistatus.Change) {
	if len(changes) == 0 {
		return
	}
	fmt.Fprintln(w, "CI:")
	for _, c := range changes {
		sha := c.SHA
		if len(sha) > 8 {
			sha = sha[:8] // as in the CI progress lines
		}
		fmt.Fprintf(w, "  %s  %s at %s\n", c.TaskID, c.State, sha)
	}
}

// printBusy lists tasks command left alone because they are being worked on.
func printBusy(w io.Writer, busy []syncer.Busy, command string) {
	if len(busy) == 0 {
		return
	}
	fmt.Fprintf(w, "Busy (being worked on; run `%s` again later):\n", command)
	for _, b := range busy {
		fmt.Fprintf(w, "  %s  %s\n", b.TaskID, b.Doing)
	}
}

// newPRNote is the text appended to a republished task's line when its hook opened a new
// pull request; "" otherwise.
func newPRNote(p syncer.Republished) string {
	if p.PRURL == "" {
		return ""
	}
	return fmt.Sprintf("  new pull request %s (was %s)", p.PRURL, p.PrevPRURL)
}
