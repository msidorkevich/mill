package cli

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/power"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// runNeeds lists what waits for the operator. It reads the store and probes the run lock; it
// takes no lock and no claims.
func runNeeds(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "needs")
	goalID := fs.String("goal", "", "list only this goal's items")
	asJSON := fs.Bool("json", false, "print one JSON document")
	allRepos := fs.Bool("all", false, "list the items of every repository in the shared store")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill needs: %v\n", err)
		return ExitError
	}
	if *allRepos {
		return runNeedsAll(ctx, env, *goalID, *asJSON)
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if *goalID != "" {
		if _, err := s.GetGoal(ctx, *goalID); err != nil {
			return fail(fmt.Errorf("goal %s: %w; list the goals with `mill goal list`", *goalID, err))
		}
	}
	opts, err := needsOptions(ctx, env, s, paths, cfg)
	if err != nil {
		return fail(err)
	}
	all, err := needs.Compute(ctx, s, opts)
	if err != nil {
		return fail(err)
	}
	items := []needs.Item{}
	for _, it := range all {
		if *goalID == "" || it.GoalID == *goalID {
			items = append(items, it)
		}
	}
	if *asJSON {
		return encodeJSON(env, "mill needs", needsDoc{Schema: schemaNeeds, Items: items})
	}
	rows, err := nrnRows(ctx, s, cfg)
	if err != nil {
		return fail(err)
	}
	printNeeds(env.Stdout, items, needsColor(env))
	nrnPrint(env.Stdout, rows, env.now())
	return ExitOK
}

// nrnRows reads the running now rows of s, with cfg's max_parallel_gates for why queued
// commands wait.
func nrnRows(ctx context.Context, s *store.Store, cfg config.Config) ([]nowrun.Row, error) {
	return nowrun.Rows(ctx, s, nowrun.Options{QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
		return s.QueuedCommandWaits(ctx, cfg.MaxParallelGates)
	}})
}

// nrnPrint prints a blank line, the heading "Running now:" and one indented line per row; it
// prints nothing when there are no rows.
func nrnPrint(w io.Writer, rows []nowrun.Row, now time.Time) {
	if len(rows) == 0 {
		return
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Running now:")
	for _, r := range rows {
		fmt.Fprintf(w, "  %s\n", nowrun.Line(r, now))
	}
}

// runNeedsAll lists the items of every repository recorded in the shared store, each with its
// own config and run lock. A repository whose root or config cannot be read is named in one
// stderr warning and skipped; then the output never says that nothing needs you.
func runNeedsAll(ctx context.Context, env Env, goalID string, asJSON bool) int {
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill needs: %v\n", err)
		return ExitError
	}
	root := ""
	// The gate limit of why queued commands wait is the current repository's, else the default.
	gatesCfg := config.Default()
	if paths, err := project.FindContext(ctx, env.Dir); err == nil {
		root = paths.Root
		if cfg, err := loadConfig(env, paths.Config); err == nil {
			gatesCfg = cfg
		}
	}
	path, err := storePath(env, root)
	if err != nil {
		return fail(err)
	}
	if _, err := os.Stat(path); err != nil {
		return fail(fmt.Errorf("open the shared store %s: %w; run `mill init` in a repository first", path, err))
	}
	s, err := store.Open(ctx, path, store.Options{Log: env.Stderr})
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if goalID != "" {
		if _, err := s.GetGoal(ctx, goalID); err != nil {
			return fail(fmt.Errorf("goal %s: %w; list the goals with `mill goal list`", goalID, err))
		}
	}
	skipped := 0
	all, err := needs.ComputeAll(ctx, s, func(r store.Repo) (needs.Options, error) {
		if _, err := os.Stat(r.Root); err != nil {
			skipped++
			fmt.Fprintf(env.Stderr, "mill needs: skipped repository %s: %v; restore it, or drop its goals\n", r.Root, err)
			return needs.Options{}, needs.ErrSkipRepo
		}
		paths := project.PathsAt(r.Root)
		cfg, err := loadConfig(env, paths.Config)
		if err != nil {
			skipped++
			fmt.Fprintf(env.Stderr, "mill needs: skipped repository %s: read %s: %v; run `mill init` there or fix the config\n", r.Root, paths.Config, err)
			return needs.Options{}, needs.ErrSkipRepo
		}
		opts, err := needsOptions(ctx, env, s, paths, cfg)
		if err != nil {
			return opts, fmt.Errorf("repository %s: %w", r.Root, err)
		}
		return opts, nil
	})
	if err != nil {
		return fail(err)
	}
	items := []needs.Item{}
	for _, it := range all {
		if goalID == "" || it.GoalID == goalID {
			items = append(items, it)
		}
	}
	if asJSON {
		return encodeJSON(env, "mill needs", needsDoc{Schema: schemaNeeds, Items: items})
	}
	// The shared store is not scoped to one repository: its rows cover every repository.
	rows, err := nrnRows(ctx, s, gatesCfg)
	if err != nil {
		return fail(err)
	}
	switch {
	case len(items) == 0 && skipped > 0:
		fmt.Fprintf(env.Stdout, "Nothing needs you in the repositories read; %d skipped (see the warnings).\n", skipped)
	case skipped > 0 && !needsOperator(items):
		fmt.Fprintf(env.Stdout, "Nothing needs you in the repositories read; %d skipped (see the warnings).\n", skipped)
		printRepoItems(env.Stdout, items, needsColor(env))
	default:
		printNeedsAll(env.Stdout, items, needsColor(env))
	}
	nrnPrint(env.Stdout, rows, env.now())
	return ExitOK
}

// needsOptions returns the needs.Options of the project: the base branch, the publish mode,
// the goals a live `mill run` works
// on, from a probe of the run lock (runlock.Scope.Covers; a run not limited to one task keeps
// every goal), the tasks a live process claims and is moving, the last merge check with env's clock to age it, the keeper
// watches, whether a CI status hook is configured, the forge of the remote and the stored notes
// PRs.
func needsOptions(ctx context.Context, env Env, s *store.Store, paths project.Paths, cfg config.Config) (needs.Options, error) {
	opts := needs.Options{Base: cfg.BaseBranch, AutoPublish: cfg.AutoPublish(), Now: env.now, CIStartGrace: cfg.CIStartGrace.Duration,
		CIHook: strings.TrimSpace(cfg.Status) != "", Root: paths.Root}
	pid, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return opts, fmt.Errorf("%w; retry, or check who holds %s", err, paths.RunLock)
	}
	if held {
		opts.RunGoals, opts.RunPID = sc.Covers, pid
		if sc.Stale != "" {
			opts.StaleRun = &needs.StaleRun{PID: pid, Goals: sc.Goals(), Started: sc.Started, Reason: sc.Stale}
		}
		if sc.Task == "" { // a lock held for one task (`mill task run`) watches nothing
			// The run's merge tick keeps every goal with unlanded work, not only the covered ones.
			opts.Scheduler = func(string) bool { return true }
		}
	}
	if !held {
		dead, isDead, err := runlock.Dead(paths.RunLock)
		if err != nil {
			return opts, fmt.Errorf("%w; retry, or check %s", err, paths.RunLock)
		}
		if isDead && dead.Scope.Task == "" { // a dead run limited to one task reports nothing
			opts.DeadRun = deadRunOf(dead)
		}
	}
	// ClaimedTasks keeps only the claims whose process is alive.
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return opts, fmt.Errorf("%w; check that the mill database is readable and retry", err)
	}
	opts.LiveClaim = func(id string) bool {
		_, ok := claims[id]
		return ok
	}
	opts.Moving = func(id string) string { return claims[id].MovePhase }
	if opts.MergeCheckedAt, opts.MergeChecked, err = s.LastMergeCheck(ctx, paths.Root); err != nil {
		return opts, err
	}
	watches, err := s.KeeperWatches(ctx)
	if err != nil {
		return opts, fmt.Errorf("%w; check that the mill database is readable and retry", err)
	}
	opts.Watch = func(goalID string) (store.KeeperWatch, bool) {
		return store.WatchForGoal(watches, paths.Root, goalID)
	}
	if opts.Commands, err = s.CommandQueue(ctx); err != nil {
		return opts, err
	}
	opts.BaseConflicts = func(ctx context.Context, id string) ([]string, error) {
		return needsBaseConflicts(ctx, s, paths.Root, cfg, id)
	}
	opts.Battery = needsBattery(env, cfg)
	opts.Forge = remoteForge(ctx, paths.Root, cfg.Remote)
	prs, _, _, err := s.NotesPRs(ctx, paths.Root)
	if err != nil {
		return opts, err
	}
	for _, pr := range prs {
		opts.NotesPRs = append(opts.NotesPRs, needs.NotesPR{Number: pr.Number, Branch: pr.Branch, URL: pr.URL, Title: pr.Title})
	}
	return opts, nil
}

// deadRunLogBytes is how much of the end of a dead run's log is read for its tail.
const deadRunLogBytes = 64 << 10

// deadRunTailLines is how many non-empty log lines a run-stopped item shows.
const deadRunTailLines = 5

// deadRunOf describes the dead run d: its stop time is the later of the lock file's and the
// log's modification times, its tail the last non-empty lines of the log. A missing or
// unreadable log leaves the lock time and an empty tail.
func deadRunOf(d runlock.DeadRun) *needs.DeadRun {
	dr := &needs.DeadRun{PID: d.PID, RunID: d.Scope.RunID, Goals: d.Scope.Goals(), Log: d.Scope.Log,
		StoppedAt: d.LastWrite}
	if d.Scope.Log == "" {
		return dr
	}
	f, err := os.Open(d.Scope.Log)
	if err != nil {
		return dr
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return dr
	}
	if info.ModTime().After(dr.StoppedAt) {
		dr.StoppedAt = info.ModTime()
	}
	start := max(info.Size()-deadRunLogBytes, 0)
	buf := make([]byte, info.Size()-start)
	n, err := f.ReadAt(buf, start)
	if err != nil && err != io.EOF {
		return dr
	}
	var lines []string
	for _, l := range strings.Split(string(buf[:n]), "\n") {
		if l = strings.TrimRight(l, " \t\r"); strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	if len(lines) > deadRunTailLines {
		lines = lines[len(lines)-deadRunTailLines:]
	}
	dr.LogTail = lines
	return dr
}

// needsBattery returns the battery state that caps or holds work, from env's power probe and
// the battery config keys; nil on power, with battery_mode off or when the state is unknown.
func needsBattery(env Env, cfg config.Config) *needs.Battery {
	st, err := env.powerProbe().State()
	d := power.Limits(cfg.BatteryMode, cfg.BatteryMinLevel, st, err)
	if !d.Battery {
		return nil
	}
	if d.Hold {
		return &needs.Battery{
			What: fmt.Sprintf("battery at %d%% is below battery_min_level %d: no agent or gate starts", st.Level, cfg.BatteryMinLevel),
			Lift: "plug in, or set battery_mode = false or lower battery_min_level in the config",
		}
	}
	return &needs.Battery{
		What: d.Reason,
		Lift: "plug in, or set battery_mode = false in the config",
	}
}

// remoteForge names the forge of remote in root by the host of its URL: "GitHub" for
// github.com, "Bitbucket" for bitbucket.org or a host containing "bitbucket", and "" when the
// forge is unknown. A remote that is not set or cannot be read leaves the forge unknown: it only
// names where to merge, and the items then say "on the forge".
func remoteForge(ctx context.Context, root, remote string) string {
	if remote == "" {
		return ""
	}
	u, err := gitx.RemoteURL(ctx, root, remote)
	if err != nil {
		return ""
	}
	return forgeOfURL(u)
}

// forgeOfURL names the forge of a remote URL (https://host/..., ssh://user@host:port/... or
// user@host:path) by its host; "" when unknown.
func forgeOfURL(raw string) string {
	raw = strings.TrimSpace(raw)
	host := ""
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		host = u.Hostname()
	} else if i := strings.Index(raw, ":"); i > 0 && !strings.Contains(raw[:i], "/") {
		host = raw[:i]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	}
	host = strings.ToLower(host)
	switch {
	case host == "github.com":
		return "GitHub"
	case host == "bitbucket.org" || strings.Contains(host, "bitbucket"):
		return "Bitbucket"
	}
	return ""
}

// printNeedsAll prints the items grouped by repository: a header line with the repository root,
// then the items as printNeeds prints them, with a blank line between repositories.
func printNeedsAll(w io.Writer, items []needs.Item, color bool) {
	if !needsOperator(items) {
		fmt.Fprintln(w, "Nothing needs you.")
	}
	printRepoItems(w, items, color)
}

// printRepoItems prints the repository groups of printNeedsAll.
func printRepoItems(w io.Writer, items []needs.Item, color bool) {
	for i := 0; i < len(items); {
		j := i
		for j < len(items) && items[j].Repo == items[i].Repo {
			j++
		}
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "Repository %s\n", items[i].Repo)
		printItems(w, items[i:j], color)
		i = j
	}
}

// needsColor reports whether the listing on env's stdout is coloured.
func needsColor(env Env) bool {
	return graph.UseColor(env.Stdout, env.getenv("NO_COLOR"), false)
}

// needsOperator reports whether any item is more than informational.
func needsOperator(items []needs.Item) bool {
	return slices.ContainsFunc(items, func(it needs.Item) bool { return !it.Info })
}

// printNeeds prints the items as printItems does, after "Nothing needs you." when none of them
// needs the operator.
func printNeeds(w io.Writer, items []needs.Item, color bool) {
	if !needsOperator(items) {
		fmt.Fprintln(w, "Nothing needs you.")
	}
	printItems(w, items, color)
}

// printItems prints one line per item: the goal, then "<task> #<PR> — <what>" (needs.Item.Subject), with the CI state of a merge item that has one (needs.Item.CILabel) before the dash, the reason when there is one, and the command that does it (an informational item has none). The
// PR URL of a merge item goes on the line under it. The title is left out. A notes PR item has
// no goal: "       notes PR #N — merge when ready  ->  merge #N on GitHub".
func printItems(w io.Writer, items []needs.Item, color bool) {
	for _, it := range items {
		if it.Kind == needs.KindKeeper {
			printKeeperItem(w, it)
			continue
		}
		line := it.Subject()
		if it.CILabel != "" {
			line += " " + graph.PaintStatus(it.CILabel, it.CIStatus(), color)
		}
		line += " — " + it.What
		if it.Reason != "" {
			if it.Kind != needs.KindRunStopped {
				line += " (reason: " + it.Reason + ")"
			}
		}
		if !it.Info || it.Kind == needs.KindBattery {
			line += "  ->  " + it.Command
		}
		fmt.Fprintf(w, "%-6s %s\n", it.GoalID, line)
		if it.Kind == needs.KindRunStopped {
			for _, l := range strings.Split(it.Reason, "\n") {
				fmt.Fprintf(w, "%-6s   %s\n", "", l)
			}
		}
		if it.PRURL != "" {
			fmt.Fprintf(w, "%-6s %s\n", "", it.PRURL)
		}
	}
}

// printKeeperItem prints the keeper item of a goal: "keeper: <step>, waiting on <waits_on>
// since <hh:mm>" when its watch has a step, then one line per queued or running keeper work.
func printKeeperItem(w io.Writer, it needs.Item) {
	if it.KeeperStep != "" {
		line := "keeper: " + it.KeeperStep
		if it.KeeperWaitsOn != "" {
			line += ", waiting on " + it.KeeperWaitsOn
			if !it.KeeperSince.IsZero() {
				line += " since " + it.KeeperSince.Local().Format("15:04")
			}
		}
		fmt.Fprintf(w, "%-6s %s\n", it.GoalID, line)
	}
	for _, k := range it.Commands {
		fmt.Fprintf(w, "%-6s %s\n", it.GoalID, k)
	}
}

// needsBaseConflicts returns the files in which the published head of task id conflicts with the
// base tip: the remote-tracking ref <remote>/<base> when it resolves, otherwise the local base
// branch. A task without a published sha has nothing to check.
func needsBaseConflicts(ctx context.Context, s *store.Store, root string, cfg config.Config, id string) ([]string, error) {
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the branch of %s: %w", id, err)
	}
	if br.PublishedSHA == "" {
		return nil, nil
	}
	// A published sha this repository does not hold (a fetched-away or foreign branch) cannot be
	// compared; the item then shows its CI state as before.
	if _, err := gitx.RevParse(ctx, root, br.PublishedSHA); err != nil {
		return nil, nil
	}
	base := cfg.BaseBranch
	if cfg.Remote != "" {
		if _, err := gitx.RevParse(ctx, root, cfg.Remote+"/"+base); err == nil {
			base = cfg.Remote + "/" + base
		}
	}
	return gitx.MergeConflicts(ctx, root, base, br.PublishedSHA)
}
